// Package lexer defines lexical analyzer.
package lexer

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/ava12/llx"
	"github.com/ava12/llx/source"
)

const (
	// ErrorTokenType is the type for fake tokens capturing broken lexemes (e.g. incorrect string literals).
	// The purpose of these tokens is to generate more informative error messages.
	// Lexer will never return a token of this type, an error with message containing token text will be returned instead.
	ErrorTokenType = LowestTokenType - 1

	// ErrorTokenName is the type name for ErrorTokenType.
	ErrorTokenName = "-error-"
)

// Lexical error codes:
const (
	// WrongCharError indicates that lexer cannot fetch any token at current position.
	// Error message contains the rune at current source position.
	WrongCharError = llx.LexicalErrors + iota

	// BadTokenError indicates that lexer has fetched a token of ErrorTokenType.
	BadTokenError
)

// Configuration errors:
var (
	// Empty token pattern or no patterns.
	ErrEmptyPattern = errors.New("empty token pattern")
	// Invalid pattern syntax.
	ErrInvalidRegexp = errors.New("invalid regular expression")
	// Invalid lexer configuration.
	ErrInvalidConfig = errors.New("invalid configuration")
)

// Config defines lexer configuration.
type Config struct {
	Groups []TokenGroup
}

// TokenGroup defines token group.
type TokenGroup struct {
	Re *regexp.Regexp
	// Each n-th element describes token type for (n+1)-th regexp capturing group.
	Types []TokenType
}

// TokenType describes token type for specific capturing group of regular expression.
type TokenType struct {
	// Type contains token type, must be <= 63. Negative values are treated as ErrorTokenType.
	Type int

	// TypeName contains token type name, ignored for error token type.
	TypeName string
}

// TokenTypeSet represents a set of expected token types, each one is coded as 1 << type.
type TokenTypeSet = uint64

const AllTokenTypes = TokenTypeSet(1<<64 - 1)

// MakeRegexp creates regular expression suitable for lexer.
// Accepts RE2 flags and a list of token patterns (must not contain capturing groups).
// Each token pattern is wrapped in a separate capturing group.
func MakeRegexp(flags string, patterns []string) (*regexp.Regexp, error) {
	if len(patterns) == 0 {
		return nil, ErrEmptyPattern
	}

	for _, pattern := range patterns {
		if pattern == "" {
			return nil, ErrEmptyPattern
		}
	}

	re := fmt.Sprintf("^(?%s:(%s))", flags, strings.Join(patterns, ")|("))
	result, e := regexp.Compile(re)
	if e != nil {
		e = fmt.Errorf("%w: %w", ErrInvalidRegexp, e)
	}
	return result, e
}

// Lexer performs lexical analysis of current source in source.Queue using regexp.Regexp.
// Lexer itself is immutable, stateless, and safe for concurrent use (i.e. the same Lexer instance
// may be used with different queues by different goroutines), but it affects queue state.
// Each token type that may be returned by lexer maps to its own regexp capturing group index.
// A match containing no captured groups is treated as insignificant lexeme (e.g. whitespace),
// in this case lexer tries to fetch a token again at new position.
// Every byte of source file must belong to some lexeme.
type Lexer struct {
	groups []group
}

type group struct {
	types    []TokenType
	re       *regexp.Regexp
	typeMask TokenTypeSet
}

// New creates new Lexer.
func New(conf Config) (*Lexer, error) {
	if len(conf.Groups) == 0 {
		return nil, ErrInvalidConfig
	}

	result := &Lexer{
		groups: make([]group, len(conf.Groups)),
	}

	for i, group := range conf.Groups {
		if group.Re == nil || len(group.Types) == 0 {
			return nil, ErrInvalidConfig
		}

		rg := &result.groups[i]
		rg.re = group.Re
		rg.types = make([]TokenType, len(group.Types))
		tm := TokenTypeSet(0)
		for j, typ := range group.Types {
			if typ.Type >= 64 {
				return nil, ErrInvalidConfig
			}

			rg.types[j].TypeName = typ.TypeName
			if typ.Type >= 0 {
				rg.types[j].Type = typ.Type
				tm |= 1 << typ.Type
			} else {
				rg.types[j].Type = ErrorTokenType
			}
		}
		rg.typeMask = tm
	}

	return result, nil
}

func wrongCharError(s *source.Source, content []byte, line, col int) *llx.Error {
	r, _ := utf8.DecodeRune(content)
	msg := fmt.Sprintf("wrong char \"%c\" (u+%x)", r, r)
	return llx.NewError(WrongCharError, msg, s.Name(), line, col)
}

func wrongTokenError(t *Token) *llx.Error {
	return llx.FormatErrorPos(t, BadTokenError, "bad token %q", t.Text())
}

func (g group) matchToken(src *source.Source, content []byte, pos int, tts TokenTypeSet) (*Token, int) {
	content = content[pos:]
	match := g.re.FindSubmatchIndex(content)
	if len(match) == 0 || match[0] != 0 || match[1] <= match[0] {
		return nil, 0
	}

	subMaskMatched := false
	for i := 2; i < len(match); i += 2 {
		if match[i] >= 0 && match[i+1] >= 0 {
			subMaskMatched = true
			sp := source.NewPos(src, pos+match[i])
			tokenType := ErrorTokenType
			typeName := ErrorTokenName
			if len(g.types) >= (i >> 1) {
				tokenType = g.types[(i>>1)-1].Type
				typeName = g.types[(i>>1)-1].TypeName
				if tokenType >= 0 && tts&(1<<tokenType) == 0 {
					continue
				}
			}
			token := NewToken(tokenType, typeName, content[match[i]:match[i+1]], sp)
			if tokenType == ErrorTokenType {
				return token, 0
			}

			return token, match[1]
		}
	}

	advance := 0
	if !subMaskMatched {
		advance = match[1]
	}
	return nil, advance
}

func (l *Lexer) fetch(q *source.Queue, tSet TokenTypeSet) (*Token, bool, error) {
	content, pos := q.ContentPos()
	src := q.Source()
	if len(content)-pos <= 0 {
		if src == nil {
			return EoiToken(), false, nil

		} else {
			q.NextSource()
			return EofToken(src), false, nil
		}
	}

	var tok, errTok *Token
	var advance, lastAdvance int

	for _, group := range l.groups {
		if group.typeMask&tSet == 0 {
			continue
		}

		tok, advance = group.matchToken(src, content, pos, tSet)
		tSet = tSet &^ group.typeMask
		if tok == nil {
			if advance > 0 {
				lastAdvance = advance
			}
			continue
		}

		if tok.Type() < 0 {
			errTok = tok
			continue
		}

		q.Skip(advance)
		return tok, advance > 0, nil
	}

	if errTok != nil {
		return nil, false, wrongTokenError(errTok)
	}

	if lastAdvance > 0 {
		q.Skip(lastAdvance)
		return nil, true, nil
	}

	return nil, false, nil
}

// Next fetches token starting at current source position and advances current position.
// Returns nil token and llx.Error and does not make any changes if there is a lexical error.
// Returns EoI token if queue is empty.
// Returns EoF token and discards current source if current position is beyond the end of current source.
func (l *Lexer) Next(q *source.Queue) (*Token, error) {
	for {
		t, advanced, e := l.fetch(q, AllTokenTypes)
		if t != nil || e != nil || !advanced {
			if t == nil && e == nil {
				content, pos := q.ContentPos()
				src := q.Source()
				line, col := src.LineCol(pos)
				e = wrongCharError(src, content[pos:], line, col)
			}
			return t, e
		}
	}
}

// NextOf fetches token of specified type starting at current source position and advances current position.
// Returns nil, nil and makes no changes if cannot fetch token of one of specified types.
// Returns nil token and llx.Error and does not make any changes if there is a lexical error.
// Returns EoI token if queue is empty.
// Returns EoF token and discards current source if current position is beyond the end of current source.
func (l *Lexer) NextOf(q *source.Queue, tts TokenTypeSet) (*Token, error) {
	for {
		t, advanced, e := l.fetch(q, tts)
		if t != nil || e != nil || !advanced {
			return t, e
		}
	}
}

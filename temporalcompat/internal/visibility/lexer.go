package visibility

import (
	"strings"
	"unicode"
)

type tokenKind uint8

const (
	tokenEOF tokenKind = iota
	tokenIdent
	tokenString
	tokenNumber
	tokenAnd
	tokenOr
	tokenNot
	tokenIn
	tokenBetween
	tokenStartsWith
	tokenIs
	tokenNull
	tokenOrder
	tokenBy
	tokenAsc
	tokenDesc
	tokenTrue
	tokenFalse
	tokenLParen
	tokenRParen
	tokenComma
	tokenOperator
)

type token struct {
	kind tokenKind
	text string
	pos  int
}

var keywordTokens = map[string]tokenKind{
	"AND":         tokenAnd,
	"OR":          tokenOr,
	"NOT":         tokenNot,
	"IN":          tokenIn,
	"BETWEEN":     tokenBetween,
	"STARTS_WITH": tokenStartsWith,
	"IS":          tokenIs,
	"NULL":        tokenNull,
	"ORDER":       tokenOrder,
	"BY":          tokenBy,
	"ASC":         tokenAsc,
	"DESC":        tokenDesc,
	"TRUE":        tokenTrue,
	"FALSE":       tokenFalse,
}

func lex(input string) ([]token, error) {
	runes := []rune(input)
	tokens := make([]token, 0, len(runes)+1)
	for i := 0; i < len(runes); {
		ch := runes[i]
		switch {
		case unicode.IsSpace(ch):
			i++
		case isIdentifierStart(ch):
			start := i
			i++
			for i < len(runes) && isIdentifierPart(runes[i]) {
				i++
			}
			text := string(runes[start:i])
			if kind, ok := keywordTokens[strings.ToUpper(text)]; ok {
				tokens = append(tokens, token{kind: kind, text: strings.ToUpper(text), pos: start})
			} else {
				tokens = append(tokens, token{kind: tokenIdent, text: text, pos: start})
			}
		case ch == '`':
			text, next, err := scanBacktickName(runes, i)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token{kind: tokenIdent, text: text, pos: i})
			i = next
		case ch == '\'' || ch == '"':
			text, next, err := scanQuotedString(runes, i)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token{kind: tokenString, text: text, pos: i})
			i = next
		case isASCIIDigit(ch) || (ch == '-' && i+1 < len(runes) && isASCIIDigit(runes[i+1])):
			text, next, err := scanNumber(runes, i)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token{kind: tokenNumber, text: text, pos: i})
			i = next
		case ch == '(':
			tokens = append(tokens, token{kind: tokenLParen, text: "(", pos: i})
			i++
		case ch == ')':
			tokens = append(tokens, token{kind: tokenRParen, text: ")", pos: i})
			i++
		case ch == ',':
			tokens = append(tokens, token{kind: tokenComma, text: ",", pos: i})
			i++
		case ch == '=' || ch == '>' || ch == '<' || ch == '!':
			op, next, ok := scanOperator(runes, i)
			if !ok {
				return nil, invalidQueryf("unexpected character %q", string(ch))
			}
			tokens = append(tokens, token{kind: tokenOperator, text: op, pos: i})
			i = next
		default:
			return nil, invalidQueryf("unexpected character %q", string(ch))
		}
	}
	tokens = append(tokens, token{kind: tokenEOF, pos: len(runes)})
	return tokens, nil
}

func isIdentifierStart(r rune) bool {
	return unicode.IsLetter(r) || r == '_'
}

func isIdentifierPart(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.'
}

func isASCIIDigit(r rune) bool {
	return r >= '0' && r <= '9'
}

func scanBacktickName(runes []rune, start int) (text string, next int, err error) {
	for i := start + 1; i < len(runes); i++ {
		if runes[i] == '`' {
			return string(runes[start+1 : i]), i + 1, nil
		}
	}
	return "", 0, invalidQueryf("unterminated backtick-quoted attribute name")
}

func scanQuotedString(runes []rune, start int) (text string, next int, err error) {
	quote := runes[start]
	var out strings.Builder
	for i := start + 1; i < len(runes); {
		ch := runes[i]
		switch ch {
		case quote:
			if i+1 < len(runes) && runes[i+1] == quote {
				out.WriteRune(quote)
				i += 2
				continue
			}
			return out.String(), i + 1, nil
		case '\\':
			if i+1 >= len(runes) {
				return "", 0, invalidQueryf("unterminated string")
			}
			next := runes[i+1]
			if next == quote || next == '\\' {
				out.WriteRune(next)
				i += 2
				continue
			}
			out.WriteRune('\\')
			i++
		default:
			out.WriteRune(ch)
			i++
		}
	}
	return "", 0, invalidQueryf("unterminated string")
}

func scanNumber(runes []rune, start int) (text string, next int, err error) {
	i := start
	if runes[i] == '-' {
		i++
	}
	for i < len(runes) && isASCIIDigit(runes[i]) {
		i++
	}
	if i < len(runes) && runes[i] == '.' {
		i++
		if i >= len(runes) || !isASCIIDigit(runes[i]) {
			return "", 0, invalidQueryf("invalid number %q", string(runes[start:i]))
		}
		for i < len(runes) && isASCIIDigit(runes[i]) {
			i++
		}
	}
	if i < len(runes) && (runes[i] == 'e' || runes[i] == 'E') {
		i++
		if i < len(runes) && (runes[i] == '+' || runes[i] == '-') {
			i++
		}
		if i >= len(runes) || !isASCIIDigit(runes[i]) {
			return "", 0, invalidQueryf("invalid number %q", string(runes[start:i]))
		}
		for i < len(runes) && isASCIIDigit(runes[i]) {
			i++
		}
	}
	return string(runes[start:i]), i, nil
}

func scanOperator(runes []rune, start int) (text string, next int, ok bool) {
	ch := runes[start]
	if start+1 < len(runes) {
		two := string(runes[start : start+2])
		switch two {
		case "!=", "<>", ">=", "<=":
			return two, start + 2, true
		}
	}
	if ch == '=' || ch == '>' || ch == '<' {
		return string(ch), start + 1, true
	}
	return "", start, false
}

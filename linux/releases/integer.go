package releases

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

var (
	hourRE   = regexp.MustCompile(`\$\((?i:hour)\)`)
	minuteRE = regexp.MustCompile(`\$\((?i:minute)\)`)
)

// Integer is an int setting's value as HTCondor's param_integer reads it:
// whole numbers with + - * and parentheses, $(MINUTE) and $(HOUR). The
// numbers are written as Python writes integers, such as 1_000 or 0x10.
func Integer(text string) (*big.Int, error) {
	expr := minuteRE.ReplaceAllLiteralString(hourRE.ReplaceAllLiteralString(text, "3600"), "60")
	toks, err := tokens(expr)
	if err != nil {
		return nil, fmt.Errorf("%s is not an integer: %w", strRepr(text), err)
	}
	p := &intParser{toks: toks}
	v, err := p.sum()
	if err == nil && p.pos < len(p.toks) {
		err = fmt.Errorf("unexpected %q", p.toks[p.pos])
	}
	if err != nil {
		return nil, fmt.Errorf("%s is not an integer: %w", strRepr(text), err)
	}
	return v, nil
}

// tokens splits an expression as Python's tokenizer would, keeping only
// numbers, + - * ( and ). Anything else that Python reads is no integer
// expression either.
func tokens(s string) ([]string, error) {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var out []string
	depth := 0
	lineStart, ended := true, false
	for i := 0; i < len(s); {
		if n, err := skip(s[i:], lineStart && depth == 0 && (len(out) == 0 || ended)); err != nil {
			return nil, err
		} else if n > 0 {
			if s[i] == '\n' {
				lineStart = true
				ended = ended || depth == 0 && len(out) > 0
			}
			i += n
			continue
		}
		if ended {
			return nil, errors.New("more than one line")
		}
		lineStart = false
		tok, err := token(s[i:])
		if err != nil {
			return nil, err
		}
		switch tok {
		case "(":
			depth++
		case ")":
			if depth == 0 {
				return nil, errors.New("unmatched )")
			}
			depth--
		}
		out = append(out, tok)
		i += len(tok)
	}
	if depth > 0 {
		return nil, errors.New("( was never closed")
	}
	return out, nil
}

// skip is the length of the white space, comment, line end or joined line at
// the start of s, which may not be indented if indentFails.
func skip(s string, indentFails bool) (int, error) {
	switch s[0] {
	case '\n':
		return 1, nil
	case '#':
		if end := strings.IndexByte(s, '\n'); end >= 0 {
			return end, nil
		}
		return len(s), nil
	case '\\':
		if len(s) > 1 && s[1] == '\n' {
			return 2, nil
		}
		return 0, errors.New("unexpected \\")
	case ' ', '\t':
		if indentFails && !blankFrom(s) {
			return 0, errors.New("unexpected indent")
		}
		return 1, nil
	case '\f':
		return 1, nil
	}
	return 0, nil
}

// token is the token at the start of s.
func token(s string) (string, error) {
	c := s[0]
	switch c {
	case '+', '-', '*':
		if len(s) > 1 && (s[1] == '=' || c == '*' && s[1] == '*') {
			return "", fmt.Errorf("unexpected %q", s[:2])
		}
		return s[:1], nil
	case '(', ')':
		return s[:1], nil
	}
	if !isDigit(c) {
		return "", fmt.Errorf("unexpected %q", s)
	}
	j := 0
	for j < len(s) && (isWord(s[j]) || s[j] == '.' && j+1 < len(s) && isDigit(s[j+1])) {
		j++
	}
	return s[:j], nil
}

// blankFrom reports whether the line that starts at s holds only white space
// or a comment.
func blankFrom(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\f':
		case '\n', '#':
			return true
		default:
			return false
		}
	}
	return true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWord(c byte) bool {
	return isDigit(c) || c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

var (
	decimalRE = regexp.MustCompile(`^(?:[1-9](?:_?[0-9])*|0+(?:_?0)*)$`)
	hexRE     = regexp.MustCompile(`^0[xX](?:_?[0-9a-fA-F])+$`)
	octalRE   = regexp.MustCompile(`^0[oO](?:_?[0-7])+$`)
	binaryRE  = regexp.MustCompile(`^0[bB](?:_?[01])+$`)
)

// literal is the value of a Python integer literal.
func literal(s string) (*big.Int, bool) {
	base := 0
	switch {
	case decimalRE.MatchString(s):
		base = 10
	case hexRE.MatchString(s):
		base, s = 16, s[2:]
	case octalRE.MatchString(s):
		base, s = 8, s[2:]
	case binaryRE.MatchString(s):
		base, s = 2, s[2:]
	default:
		return nil, false
	}
	return new(big.Int).SetString(strings.ReplaceAll(s, "_", ""), base)
}

type intParser struct {
	toks []string
	pos  int
}

func (p *intParser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

// sum is term (("+" | "-") term)*.
func (p *intParser) sum() (*big.Int, error) {
	v, err := p.product()
	if err != nil {
		return nil, err
	}
	for op := p.peek(); op == "+" || op == "-"; op = p.peek() {
		p.pos++
		w, err := p.product()
		if err != nil {
			return nil, err
		}
		if op == "+" {
			v = new(big.Int).Add(v, w)
		} else {
			v = new(big.Int).Sub(v, w)
		}
	}
	return v, nil
}

// product is unary ("*" unary)*.
func (p *intParser) product() (*big.Int, error) {
	v, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.peek() == "*" {
		p.pos++
		w, err := p.unary()
		if err != nil {
			return nil, err
		}
		v = new(big.Int).Mul(v, w)
	}
	return v, nil
}

// unary is "-" unary, or a number, or a sum in parentheses. Python reads a
// unary "+" too, but it is not an integer expression.
func (p *intParser) unary() (*big.Int, error) {
	switch t := p.peek(); t {
	case "-":
		p.pos++
		v, err := p.unary()
		if err != nil {
			return nil, err
		}
		return new(big.Int).Neg(v), nil
	case "(":
		p.pos++
		v, err := p.sum()
		if err != nil {
			return nil, err
		}
		if p.peek() != ")" {
			return nil, errors.New("( was never closed")
		}
		p.pos++
		return v, nil
	case "":
		return nil, errors.New("unexpected end")
	default:
		v, ok := literal(t)
		if !ok {
			return nil, fmt.Errorf("%q is not a whole number", t)
		}
		p.pos++
		return v, nil
	}
}

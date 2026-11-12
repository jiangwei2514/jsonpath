package jsonpath

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// This file translates I-Regexp (RFC 9485) into Go regexp (RE2) syntax.
//
// Notable translations:
//   - "." matches any character except LF and CR: [^\n\r]
//   - "^" and "$" outside character classes are anchors at the start and end
//     of the input (matching the JSONPath Compliance Test Suite)
//   - \p{Cn} and \p{C} include unassigned code points, which Go does not
//     provide a table for; they are expressed as complements of the assigned
//     categories. \p{Cn} is not supported inside character class expressions,
//     and \p{C} there does not cover unassigned code points.
//   - group nesting and quantifier bounds are limited to what Go's regexp
//     accepts; see maxRegexpNesting and maxRegexpQuantifier.

// assignedCategories lists the general categories of assigned code points.
const (
	assignedNonOther = `\p{L}\p{M}\p{N}\p{P}\p{S}\p{Z}`
	assignedAll      = assignedNonOther + `\p{Cc}\p{Cf}\p{Co}\p{Cs}`
)

var iregexpCategories = map[string]bool{
	"L": true, "Ll": true, "Lm": true, "Lo": true, "Lt": true, "Lu": true,
	"M": true, "Mc": true, "Me": true, "Mn": true,
	"N": true, "Nd": true, "Nl": true, "No": true,
	"P": true, "Pc": true, "Pd": true, "Pe": true, "Pf": true, "Pi": true, "Po": true, "Ps": true,
	"Z": true, "Zl": true, "Zp": true, "Zs": true,
	"S": true, "Sc": true, "Sk": true, "Sm": true, "So": true,
	"C": true, "Cc": true, "Cf": true, "Cn": true, "Co": true,
}

// maxRegexpNesting bounds the nesting of parentheses in an I-Regexp. Patterns
// come from the query or from the document being queried, and the translator
// recurses once per level, so without a bound an untrusted pattern could
// exhaust the stack, which is fatal rather than a recoverable panic. Go's
// regexp rejects deeper expressions too.
const maxRegexpNesting = 1000

// maxRegexpQuantifier is the largest value allowed in a quantifier. RFC 9485
// sets no bound, but Go's regexp rejects larger repetition counts, and a
// pattern that cannot be translated must be rejected here instead of silently
// never matching.
const maxRegexpQuantifier = 1000

// compileIRegexp compiles an I-Regexp. If full is true the expression must
// match the entire input (match()); otherwise it may match a substring
// (search()).
func compileIRegexp(pattern string, full bool) (*regexp.Regexp, error) {
	if !utf8.ValidString(pattern) {
		return nil, fmt.Errorf("i-regexp: invalid UTF-8")
	}
	t := &reTranslator{src: pattern}
	if full {
		t.out.WriteString(`\A(?:`)
	} else {
		t.out.WriteString(`(?:`)
	}
	if err := t.regexp(); err != nil {
		return nil, err
	}
	if t.pos != len(t.src) {
		return nil, t.errorf("unexpected character")
	}
	if full {
		t.out.WriteString(`)\z`)
	} else {
		t.out.WriteString(`)`)
	}
	return regexp.Compile(t.out.String())
}

type reTranslator struct {
	src string
	pos int
	out strings.Builder
	// depth is the number of groups being translated, see maxRegexpNesting.
	depth int
}

func (t *reTranslator) errorf(format string, args ...any) error {
	return fmt.Errorf("i-regexp: offset %d: %s", t.pos, fmt.Sprintf(format, args...))
}

func (t *reTranslator) peek() (rune, int) {
	if t.pos >= len(t.src) {
		return -1, 0
	}
	return utf8.DecodeRuneInString(t.src[t.pos:])
}

func (t *reTranslator) peekByteAt(off int) int {
	if t.pos+off >= len(t.src) {
		return -1
	}
	return int(t.src[t.pos+off])
}

// regexp = branch *( "|" branch )
func (t *reTranslator) regexp() error {
	for {
		if err := t.branch(); err != nil {
			return err
		}
		if r, _ := t.peek(); r != '|' {
			return nil
		}
		t.pos++
		t.out.WriteByte('|')
	}
}

// branch = *piece
func (t *reTranslator) branch() error {
	for {
		if r, _ := t.peek(); r == -1 || r == '|' || r == ')' {
			return nil
		}
		if err := t.piece(); err != nil {
			return err
		}
	}
}

// piece = atom [ quantifier ]
func (t *reTranslator) piece() error {
	if err := t.atom(); err != nil {
		return err
	}
	switch r, _ := t.peek(); r {
	case '*', '+', '?':
		t.pos++
		t.out.WriteRune(r)
	case '{':
		t.pos++
		lo := t.digits()
		if lo == "" {
			return t.errorf("missing quantifier bound")
		}
		l, ok := quantifierValue(lo)
		if !ok {
			return t.errorf("quantifier %s out of range", lo)
		}
		t.out.WriteString("{" + lo)
		if r, _ := t.peek(); r == ',' {
			t.pos++
			hi := t.digits()
			t.out.WriteString("," + hi)
			if hi != "" {
				h, ok := quantifierValue(hi)
				if !ok {
					return t.errorf("quantifier %s out of range", hi)
				}
				if h < l {
					return t.errorf("invalid quantifier range")
				}
			}
		}
		if r, _ := t.peek(); r != '}' {
			return t.errorf("unterminated quantifier")
		}
		t.pos++
		t.out.WriteByte('}')
	}
	return nil
}

func (t *reTranslator) digits() string {
	start := t.pos
	for t.pos < len(t.src) && t.src[t.pos] >= '0' && t.src[t.pos] <= '9' {
		t.pos++
	}
	return t.src[start:t.pos]
}

// quantifierValue returns the value of s, a run of digits, and reports whether
// it is at most maxRegexpQuantifier. It stops at the first bound that is too
// large, so a very long run of digits costs nothing and cannot overflow.
func quantifierValue(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
		if n > maxRegexpQuantifier {
			return 0, false
		}
	}
	return n, true
}

// atom = NormalChar / charClass / ( "(" i-regexp ")" )
func (t *reTranslator) atom() error {
	r, size := t.peek()
	switch r {
	case -1:
		return t.errorf("unexpected end of pattern")
	case '(':
		return t.group()
	case '.':
		t.pos++
		t.out.WriteString(`[^\n\r]`)
	case '^', '$':
		// Treated as start/end-of-input anchors, as the JSONPath Compliance
		// Test Suite and common implementations do.
		t.pos++
		t.out.WriteRune(r)
	case '\\':
		t.pos++
		r, size := t.peek()
		if r == 'p' || r == 'P' {
			name, neg, err := t.property()
			if err != nil {
				return err
			}
			t.out.WriteString(propertyOutsideClass(name, neg))
			return nil
		}
		v, ok := singleCharEsc(r)
		if !ok {
			return t.errorf("invalid escape")
		}
		t.pos += size
		t.out.WriteString(regexp.QuoteMeta(string(v)))
	case '[':
		return t.class()
	case ')', '*', '+', '?', '{', '}', '|', ']':
		return t.errorf("unexpected %q", r)
	default:
		t.pos += size
		t.out.WriteString(regexp.QuoteMeta(string(r)))
	}
	return nil
}

// group parses "( i-regexp )", the only production that makes the translator
// recurse, so it is where the nesting is bounded; see maxRegexpNesting.
func (t *reTranslator) group() error {
	if t.depth >= maxRegexpNesting {
		return t.errorf("pattern nested more than %d levels deep", maxRegexpNesting)
	}
	t.depth++
	defer func() { t.depth-- }()
	t.pos++
	t.out.WriteString("(?:")
	if err := t.regexp(); err != nil {
		return err
	}
	if r, _ := t.peek(); r != ')' {
		return t.errorf("missing ')'")
	}
	t.pos++
	t.out.WriteByte(')')
	return nil
}

// singleCharEsc decodes the character following a backslash in a
// SingleCharEsc production.
func singleCharEsc(r rune) (rune, bool) {
	switch r {
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	case '(', ')', '*', '+', '-', '.', '?', '[', '\\', ']', '^', '{', '|', '}':
		return r, true
	}
	return 0, false
}

// property parses "p{...}" or "P{...}" after a backslash.
func (t *reTranslator) property() (name string, neg bool, err error) {
	neg = t.src[t.pos] == 'P'
	t.pos++
	if r, _ := t.peek(); r != '{' {
		return "", false, t.errorf("expected '{'")
	}
	t.pos++
	end := strings.IndexByte(t.src[t.pos:], '}')
	if end < 0 {
		return "", false, t.errorf("unterminated property")
	}
	name = t.src[t.pos : t.pos+end]
	if !iregexpCategories[name] {
		return "", false, t.errorf("unsupported property %q", name)
	}
	t.pos += end + 1
	return name, neg, nil
}

func propertyOutsideClass(name string, neg bool) string {
	switch name {
	case "Cn":
		if neg {
			return "[" + assignedAll + "]"
		}
		return "[^" + assignedAll + "]"
	case "C":
		if neg {
			return "[" + assignedNonOther + "]"
		}
		return "[^" + assignedNonOther + "]"
	}
	if neg {
		return `\P{` + name + `}`
	}
	return `\p{` + name + `}`
}

func (t *reTranslator) propertyInsideClass(name string, neg bool) (string, error) {
	switch {
	case name == "Cn" && neg:
		return assignedAll, nil
	case name == "C" && neg:
		return assignedNonOther, nil
	case name == "Cn":
		return "", t.errorf(`\p{Cn} inside a character class is not supported`)
	}
	if neg {
		return `\P{` + name + `}`, nil
	}
	return `\p{` + name + `}`, nil
}

// class parses
// charClassExpr = "[" [ "^" ] ( "-" / CCE1 ) *CCE1 [ "-" ] "]".
func (t *reTranslator) class() error {
	t.pos++
	t.out.WriteByte('[')
	if r, _ := t.peek(); r == '^' {
		t.pos++
		t.out.WriteByte('^')
	}
	first := true
	for {
		r, _ := t.peek()
		switch {
		case r == -1:
			return t.errorf("unterminated character class")
		case r == ']' && !first:
			t.pos++
			t.out.WriteByte(']')
			return nil
		case r == '-':
			if !first && t.peekByteAt(1) != ']' {
				return t.errorf("unexpected '-' in character class")
			}
			t.pos++
			writeClassChar(&t.out, '-')
			first = false
			continue
		case r == '\\' && (t.peekByteAt(1) == 'p' || t.peekByteAt(1) == 'P'):
			t.pos++
			name, neg, err := t.property()
			if err != nil {
				return err
			}
			s, err := t.propertyInsideClass(name, neg)
			if err != nil {
				return err
			}
			t.out.WriteString(s)
			first = false
			continue
		}
		lo, err := t.classChar()
		if err != nil {
			return err
		}
		if t.peekByteAt(0) == '-' && t.peekByteAt(1) != ']' && t.peekByteAt(1) != -1 {
			t.pos++
			if t.peekByteAt(0) == '\\' && (t.peekByteAt(1) == 'p' || t.peekByteAt(1) == 'P') {
				return t.errorf("invalid character class range")
			}
			hi, err := t.classChar()
			if err != nil {
				return err
			}
			if hi < lo {
				return t.errorf("invalid character class range")
			}
			writeClassChar(&t.out, lo)
			t.out.WriteByte('-')
			writeClassChar(&t.out, hi)
		} else {
			writeClassChar(&t.out, lo)
		}
		first = false
	}
}

// classChar parses CCchar.
func (t *reTranslator) classChar() (rune, error) {
	r, size := t.peek()
	switch r {
	case -1:
		return 0, t.errorf("unterminated character class")
	case '\\':
		t.pos++
		r, size := t.peek()
		v, ok := singleCharEsc(r)
		if !ok {
			return 0, t.errorf("invalid escape in character class")
		}
		t.pos += size
		return v, nil
	case '[', ']', '-':
		return 0, t.errorf("unexpected %q in character class", r)
	}
	t.pos += size
	return r, nil
}

func writeClassChar(b *strings.Builder, r rune) {
	fmt.Fprintf(b, `\x{%x}`, r)
}

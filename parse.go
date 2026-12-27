package jsonpath

import (
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SyntaxError reports an invalid JSONPath query: either a violation of the
// RFC 9535 grammar or an expression that is not well-typed.
type SyntaxError struct {
	Query  string // the query being parsed
	Offset int    // byte offset in Query where the error was detected
	Msg    string // description of the error
}

// Error shows the query, or for a long query only the part around Offset, so
// that the message stays short whatever the size of the query.
func (e *SyntaxError) Error() string {
	const context = 32 // bytes of the query shown on each side of Offset
	q := e.Query
	if len(q) <= 2*context {
		return fmt.Sprintf("jsonpath: %s at offset %d in %q", e.Msg, e.Offset, q)
	}
	off := min(max(e.Offset, 0), len(q))
	start, end := max(off-context, 0), min(off+context, len(q))
	for i := max(start-utf8.UTFMax+1, 0); i < start; i++ {
		if _, size := utf8.DecodeRuneInString(q[i:]); i+size > start {
			start = i + size
			break
		}
	}
	for i := max(end-utf8.UTFMax+1, 0); i < end; i++ {
		if _, size := utf8.DecodeRuneInString(q[i:]); i+size > end {
			end = i
			break
		}
	}
	var before, after string
	if start > 0 {
		before = "..."
	}
	if end < len(q) {
		after = "..."
	}
	return fmt.Sprintf("jsonpath: %s at offset %d in %s%q%s", e.Msg, e.Offset, before, q[start:end], after)
}

// I-JSON (RFC 7493) range for integers used in index and slice selectors.
const maxSafeInt = 1<<53 - 1

// maxNesting bounds how deeply filter expressions nest: parentheses, filters
// nested in filter queries and function arguments each add a level. The parser
// and the evaluator recurse on these levels, so without a bound a query could
// exhaust the stack, which is fatal rather than a recoverable panic.
const maxNesting = 1000

type parser struct {
	funcs map[string]*function
	src   string
	pos   int
	// depth is the number of logical expressions being parsed, see maxNesting.
	depth int
	// root collects the fields used by absolute queries in filters, including
	// nested filters. A non-nil but invalid plan requires the full root.
	root *filterPlan
}

func (p *parser) errorf(pos int, format string, args ...any) error {
	return &SyntaxError{Query: p.src, Offset: pos, Msg: fmt.Sprintf(format, args...)}
}

func (p *parser) eof() bool { return p.pos >= len(p.src) }

func (p *parser) peek() byte {
	if p.pos >= len(p.src) {
		return 0
	}
	return p.src[p.pos]
}

// skipS skips blank space: S = *( %x20 / %x09 / %x0A / %x0D ).
func (p *parser) skipS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

// isDigit reports whether c is DIGIT = %x30-39.
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// jsonpath-query = root-identifier segments
func (p *parser) parseQuery() (query, error) {
	if !utf8.ValidString(p.src) {
		return query{}, p.errorf(0, "query is not valid UTF-8")
	}
	if p.peek() != '$' {
		return query{}, p.errorf(0, "query must start with '$'")
	}
	p.pos++
	segs, err := p.parseSegments()
	if err != nil {
		return query{}, err
	}
	if !p.eof() {
		return query{}, p.errorf(p.pos, "unexpected character %q", p.src[p.pos])
	}
	q := query{
		segments: segs,
		lazy:     hasDescendant(segs),
		singular: isSingularQuery(segs),
		tail:     uint32(staticTail(segs)),
	}
	wholeLoc, prefixLen, prefixLoc := staticLocations(segs)
	q.prefixLen = prefixLen
	q.loc = wholeLoc
	if prefixLen > 0 {
		q.loc = prefixLoc
	}
	return q, nil
}

// hasDescendant reports whether one of segs is a descendant segment, which is
// what makes a query visit many nodes that select nothing.
func hasDescendant(segs []*segment) bool {
	for _, s := range segs {
		if s.descendant {
			return true
		}
	}
	return false
}

// segments = *( S segment )
// segment = child-segment / descendant-segment
// child-segment = bracketed-selection / ( "." ( wildcard-selector / member-name-shorthand ) )
// descendant-segment = ".." ( bracketed-selection / wildcard-selector / member-name-shorthand )
//
// Both alternatives of segment are parsed here: descendant reports the ".."
// form, which is the only one that also allows a bracketed selection.
func (p *parser) parseSegments() ([]*segment, error) {
	var segs []*segment
	for {
		save := p.pos
		p.skipS()
		switch p.peek() {
		case '[':
			sels, space, err := p.parseBracketed()
			if err != nil {
				return nil, err
			}
			segs = append(segs, &segment{selectors: sels, bracketSpace: space})
		case '.':
			descendant := p.pos+1 < len(p.src) && p.src[p.pos+1] == '.'
			if descendant {
				p.pos += 2
			} else {
				p.pos++
			}
			var sels []selector
			switch {
			case descendant && p.peek() == '[':
				var err error
				if sels, _, err = p.parseBracketed(); err != nil {
					return nil, err
				}
			case p.peek() == '*':
				p.pos++
				sels = []selector{wildcardSelector{}}
			default:
				name, ok := p.parseShorthand()
				if !ok {
					return nil, p.errorf(p.pos, "expected member name or '*' after '.'")
				}
				sels = []selector{&nameSelector{name: name}}
			}
			segs = append(segs, &segment{descendant: descendant, selectors: sels})
		default:
			p.pos = save
			return segs, nil
		}
	}
}

// isNameFirst reports whether r is name-first, one of the alternatives of the
// member-name-shorthand rule: ALPHA / "_" / %x80-10FFFF.
func isNameFirst(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || r >= 0x80
}

// member-name-shorthand = name-first *name-char
func (p *parser) parseShorthand() (string, bool) {
	start := p.pos
	for p.pos < len(p.src) {
		r, size := utf8.DecodeRuneInString(p.src[p.pos:])
		if !isNameFirst(r) && !(p.pos > start && r >= '0' && r <= '9') {
			break
		}
		p.pos += size
	}
	return p.src[start:p.pos], p.pos > start
}

// bracketed-selection = "[" S selector *( S "," S selector ) S "]"
func (p *parser) parseBracketed() ([]selector, bool, error) {
	p.pos++
	var sels []selector
	var space bool
	for {
		start := p.pos
		p.skipS()
		space = space || p.pos != start
		sel, err := p.parseSelector()
		if err != nil {
			return nil, false, err
		}
		sels = append(sels, sel)
		start = p.pos
		p.skipS()
		space = space || p.pos != start
		switch p.peek() {
		case ',':
			p.pos++
		case ']':
			p.pos++
			return sels, space, nil
		default:
			return nil, false, p.errorf(p.pos, "expected ',' or ']'")
		}
	}
}

// selector = name-selector / wildcard-selector / slice-selector / index-selector / filter-selector
func (p *parser) parseSelector() (selector, error) {
	switch c := p.peek(); {
	case c == '\'' || c == '"':
		name, err := p.parseStringLiteral()
		if err != nil {
			return nil, err
		}
		return &nameSelector{name: name}, nil
	case c == '*':
		p.pos++
		return wildcardSelector{}, nil
	case c == '?':
		p.pos++
		p.skipS()
		start := p.pos
		e, err := p.parseLogicalOr()
		if err != nil {
			return nil, err
		}
		l, err := p.toLogical(e, start)
		if err != nil {
			return nil, err
		}
		return &filterSelector{expr: l}, nil
	case c == ':' || c == '-' || isDigit(c):
		return p.parseIndexOrSlice()
	}
	return nil, p.errorf(p.pos, "invalid selector")
}

// index-selector = int
// slice-selector = [ start S ] ":" S [ end S ] [ ":" [ S step ] ]
func (p *parser) parseIndexOrSlice() (selector, error) {
	s := &sliceSelector{step: 1}
	if p.peek() != ':' {
		n, err := p.parseInt()
		if err != nil {
			return nil, err
		}
		save := p.pos
		p.skipS()
		if p.peek() != ':' {
			p.pos = save
			return &indexSelector{index: n}, nil
		}
		s.start, s.hasStart = n, true
	}
	p.pos++ // first ':'
	p.skipS()
	if c := p.peek(); c == '-' || isDigit(c) {
		n, err := p.parseInt()
		if err != nil {
			return nil, err
		}
		s.end, s.hasEnd = n, true
		p.skipS()
	}
	if p.peek() == ':' {
		p.pos++
		save := p.pos
		p.skipS()
		if c := p.peek(); c == '-' || isDigit(c) {
			n, err := p.parseInt()
			if err != nil {
				return nil, err
			}
			s.step = n
		} else {
			p.pos = save
		}
	}
	return s, nil
}

// int = "0" / ( [ "-" ] DIGIT1 *DIGIT ), restricted to the I-JSON range.
func (p *parser) parseInt() (int64, error) {
	start := p.pos
	if p.peek() == '-' {
		p.pos++
	}
	if !isDigit(p.peek()) {
		return 0, p.errorf(p.pos, "expected digit")
	}
	if p.peek() == '0' {
		p.pos++
		if p.pos-start == 2 {
			return 0, p.errorf(start, "negative zero is not a valid integer")
		}
		if isDigit(p.peek()) {
			return 0, p.errorf(start, "leading zeros are not allowed")
		}
		return 0, nil
	}
	for isDigit(p.peek()) {
		p.pos++
	}
	n, err := strconv.ParseInt(p.src[start:p.pos], 10, 64)
	if err != nil || n > maxSafeInt || n < -maxSafeInt {
		return 0, p.errorf(start, "integer %s out of range", p.src[start:p.pos])
	}
	return n, nil
}

// parseStringLiteral parses a single- or double-quoted string literal:
// string-literal = %x22 *double-quoted %x22 / %x27 *single-quoted %x27
// ("string" or 'string'). The two differ only in the quote that ends them, and
// in that \" is only an escape in a double-quoted literal and \' only in a
// single-quoted one; both accept the same escapable characters.
func (p *parser) parseStringLiteral() (string, error) {
	quote := p.src[p.pos]
	p.pos++
	var b strings.Builder
	for {
		if p.eof() {
			return "", p.errorf(p.pos, "unterminated string literal")
		}
		c := p.src[p.pos]
		switch {
		case c == quote:
			p.pos++
			return b.String(), nil
		case c == '\\':
			p.pos++
			if p.eof() {
				return "", p.errorf(p.pos, "unterminated string literal")
			}
			e := p.src[p.pos]
			p.pos++
			switch e {
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '/', '\\':
				b.WriteByte(e)
			case quote:
				b.WriteByte(quote)
			case 'u':
				r, err := p.parseUnicodeEscape()
				if err != nil {
					return "", err
				}
				b.WriteRune(r)
			default:
				return "", p.errorf(p.pos-2, "invalid escape sequence \\%c", e)
			}
		case c < 0x20:
			return "", p.errorf(p.pos, "control character in string literal")
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
}

// parseUnicodeEscape parses hexchar after "\u", including surrogate pairs:
// hexchar = non-surrogate / ( high-surrogate "\" %x75 low-surrogate )
func (p *parser) parseUnicodeEscape() (rune, error) {
	start := p.pos - 2
	hi, err := p.parseHex4()
	if err != nil {
		return 0, err
	}
	switch {
	case hi >= 0xDC00 && hi <= 0xDFFF:
		return 0, p.errorf(start, "unpaired low surrogate")
	case hi >= 0xD800 && hi <= 0xDBFF:
		if !strings.HasPrefix(p.src[p.pos:], `\u`) {
			return 0, p.errorf(start, "unpaired high surrogate")
		}
		p.pos += 2
		lo, err := p.parseHex4()
		if err != nil {
			return 0, err
		}
		if lo < 0xDC00 || lo > 0xDFFF {
			return 0, p.errorf(start, "invalid surrogate pair")
		}
		return 0x10000 + (hi-0xD800)<<10 + (lo - 0xDC00), nil
	}
	return hi, nil
}

// parseHex4 parses 4HEXDIG, the digits shared by non-surrogate,
// high-surrogate and low-surrogate.
func (p *parser) parseHex4() (rune, error) {
	if p.pos+4 > len(p.src) {
		return 0, p.errorf(p.pos, "invalid unicode escape")
	}
	var r rune
	for i := range 4 {
		c := p.src[p.pos+i]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, p.errorf(p.pos, "invalid unicode escape")
		}
		r = r<<4 | rune(d)
	}
	p.pos += 4
	return r, nil
}

// expr is a parsed (sub)expression whose type is resolved by its context.
type expr struct {
	kind    exprKind
	logical logicalExpr
	lit     *Value
	query   *query
	call    *funcCall
}

type exprKind uint8

const (
	exprLogical exprKind = iota // logical-or/and/not, paren-expr, comparison
	exprLiteral
	exprQuery
	exprFunc
)

// logical-or-expr = logical-and-expr *( S "||" S logical-and-expr )
//
// Every nested expression, in parentheses, a filter or a function argument, is
// parsed from here, so this is where the nesting is bounded; see maxNesting.
func (p *parser) parseLogicalOr() (expr, error) {
	if p.depth == maxNesting {
		return expr{}, p.errorf(p.pos, "expression nested more than %d levels deep", maxNesting)
	}
	p.depth++
	defer func() { p.depth-- }()
	start := p.pos
	first, err := p.parseLogicalAnd()
	if err != nil {
		return expr{}, err
	}
	var terms orExpr
	for {
		save := p.pos
		p.skipS()
		if !strings.HasPrefix(p.src[p.pos:], "||") {
			p.pos = save
			break
		}
		if terms == nil {
			l, err := p.toLogical(first, start)
			if err != nil {
				return expr{}, err
			}
			terms = orExpr{l}
		}
		p.pos += 2
		p.skipS()
		pos := p.pos
		next, err := p.parseLogicalAnd()
		if err != nil {
			return expr{}, err
		}
		l, err := p.toLogical(next, pos)
		if err != nil {
			return expr{}, err
		}
		terms = append(terms, l)
	}
	if terms == nil {
		return first, nil
	}
	return expr{kind: exprLogical, logical: terms}, nil
}

// logical-and-expr = basic-expr *( S "&&" S basic-expr )
func (p *parser) parseLogicalAnd() (expr, error) {
	start := p.pos
	first, err := p.parseBasic()
	if err != nil {
		return expr{}, err
	}
	var terms andExpr
	for {
		save := p.pos
		p.skipS()
		if !strings.HasPrefix(p.src[p.pos:], "&&") {
			p.pos = save
			break
		}
		if terms == nil {
			l, err := p.toLogical(first, start)
			if err != nil {
				return expr{}, err
			}
			terms = andExpr{l}
		}
		p.pos += 2
		p.skipS()
		pos := p.pos
		next, err := p.parseBasic()
		if err != nil {
			return expr{}, err
		}
		l, err := p.toLogical(next, pos)
		if err != nil {
			return expr{}, err
		}
		terms = append(terms, l)
	}
	if terms == nil {
		return first, nil
	}
	return expr{kind: exprLogical, logical: terms}, nil
}

// basic-expr = paren-expr / comparison-expr / test-expr
func (p *parser) parseBasic() (expr, error) {
	start := p.pos
	switch p.peek() {
	case '!':
		p.pos++
		p.skipS()
		pos := p.pos
		var inner expr
		var err error
		if p.peek() == '(' {
			inner, err = p.parseParen()
		} else {
			inner, err = p.parsePrimary()
		}
		if err != nil {
			return expr{}, err
		}
		l, err := p.toLogical(inner, pos)
		if err != nil {
			return expr{}, err
		}
		return expr{kind: exprLogical, logical: notExpr{l}}, nil
	case '(':
		return p.parseParen()
	}
	left, err := p.parsePrimary()
	if err != nil {
		return expr{}, err
	}
	save := p.pos
	p.skipS()
	op, ok := p.parseCmpOp()
	if !ok {
		p.pos = save
		return left, nil
	}
	p.skipS()
	rpos := p.pos
	right, err := p.parsePrimary()
	if err != nil {
		return expr{}, err
	}
	l, err := p.toComparable(left, start)
	if err != nil {
		return expr{}, err
	}
	r, err := p.toComparable(right, rpos)
	if err != nil {
		return expr{}, err
	}
	return expr{kind: exprLogical, logical: compareExpr{op: op, left: l, right: r}}, nil
}

// comparison-op = "==" / "!=" / "<" / ">" / "<=" / ">="
func (p *parser) parseCmpOp() (cmpOp, bool) {
	rest := p.src[p.pos:]
	for _, c := range [...]struct {
		s  string
		op cmpOp
	}{{"==", opEq}, {"!=", opNe}, {"<=", opLe}, {">=", opGe}, {"<", opLt}, {">", opGt}} {
		if strings.HasPrefix(rest, c.s) {
			p.pos += len(c.s)
			return c.op, true
		}
	}
	return 0, false
}

// paren-expr (without the optional "!") = "(" S logical-expr S ")"
func (p *parser) parseParen() (expr, error) {
	p.pos++
	p.skipS()
	start := p.pos
	e, err := p.parseLogicalOr()
	if err != nil {
		return expr{}, err
	}
	p.skipS()
	if p.peek() != ')' {
		return expr{}, p.errorf(p.pos, "expected ')'")
	}
	p.pos++
	l, err := p.toLogical(e, start)
	if err != nil {
		return expr{}, err
	}
	return expr{kind: exprLogical, logical: l}, nil
}

// parsePrimary parses a literal, a filter query or a function expression, the
// three things that both a comparable and a test-expr can be:
// literal = number / string-literal / true / false / null
// filter-query = rel-query / jsonpath-query
func (p *parser) parsePrimary() (expr, error) {
	start := p.pos
	switch c := p.peek(); {
	case c == '$' || c == '@':
		p.pos++
		segs, err := p.parseSegments()
		if err != nil {
			return expr{}, err
		}
		if c == '$' {
			if p.root == nil {
				p.root = &filterPlan{valid: true}
				p.root.nodes = p.root.inline[:1]
			}
			p.root.valid = p.root.valid && p.root.projectRoot(segs)
		}
		q := &query{relative: c == '@', segments: segs, singular: isSingularQuery(segs)}
		return expr{kind: exprQuery, query: q}, nil
	case c == '\'' || c == '"':
		s, err := p.parseStringLiteral()
		if err != nil {
			return expr{}, err
		}
		if !fitsLen(len(s)) {
			return expr{}, p.errorf(start, "string literal too long")
		}
		return expr{kind: exprLiteral, lit: String(s)}, nil
	case c == '-' || isDigit(c):
		return p.parseNumber()
	case c >= 'a' && c <= 'z':
		for p.pos < len(p.src) {
			c := p.src[p.pos]
			if !(c >= 'a' && c <= 'z' || isDigit(c) || c == '_') {
				break
			}
			p.pos++
		}
		name := p.src[start:p.pos]
		if p.peek() == '(' {
			return p.parseFunction(name, start)
		}
		switch name {
		case "true":
			return expr{kind: exprLiteral, lit: trueValue}, nil
		case "false":
			return expr{kind: exprLiteral, lit: falseValue}, nil
		case "null":
			return expr{kind: exprLiteral, lit: nullValue}, nil
		}
		return expr{}, p.errorf(start, "unexpected identifier %q", name)
	}
	if p.eof() {
		return expr{}, p.errorf(p.pos, "unexpected end of query")
	}
	return expr{}, p.errorf(p.pos, "unexpected character %q", p.src[p.pos])
}

// number = ( int / "-0" ) [ frac ] [ exp ]
func (p *parser) parseNumber() (expr, error) {
	start := p.pos
	if p.peek() == '-' {
		p.pos++
	}
	if !isDigit(p.peek()) {
		return expr{}, p.errorf(p.pos, "invalid number")
	}
	if p.peek() == '0' {
		p.pos++
		if isDigit(p.peek()) {
			return expr{}, p.errorf(start, "leading zeros are not allowed")
		}
	} else {
		for isDigit(p.peek()) {
			p.pos++
		}
	}
	if p.peek() == '.' {
		p.pos++
		if !isDigit(p.peek()) {
			return expr{}, p.errorf(p.pos, "expected digit after decimal point")
		}
		for isDigit(p.peek()) {
			p.pos++
		}
	}
	if c := p.peek(); c == 'e' || c == 'E' {
		p.pos++
		if c := p.peek(); c == '+' || c == '-' {
			p.pos++
		}
		if !isDigit(p.peek()) {
			return expr{}, p.errorf(p.pos, "expected digit in exponent")
		}
		for isDigit(p.peek()) {
			p.pos++
		}
	}
	if !fitsLen(p.pos - start) {
		return expr{}, p.errorf(start, "number literal too long")
	}
	lit, ok := numberFromText(p.src[start:p.pos])
	if !ok {
		return expr{}, p.errorf(start, "number literal out of range")
	}
	return expr{kind: exprLiteral, lit: lit}, nil
}

// function-expr = function-name "(" S [ function-argument
// *( S "," S function-argument ) ] S ")"
func (p *parser) parseFunction(name string, start int) (expr, error) {
	fn := p.funcs[name]
	if fn == nil {
		return expr{}, p.errorf(start, "unknown function %s()", name)
	}
	p.pos++ // '('
	p.skipS()
	var args []expr
	var argPos []int
	if p.peek() != ')' {
		for {
			argPos = append(argPos, p.pos)
			a, err := p.parseLogicalOr()
			if err != nil {
				return expr{}, err
			}
			args = append(args, a)
			p.skipS()
			if p.peek() != ',' {
				break
			}
			p.pos++
			p.skipS()
		}
	}
	if p.peek() != ')' {
		return expr{}, p.errorf(p.pos, "expected ',' or ')' in arguments of %s()", name)
	}
	p.pos++
	if len(args) != len(fn.Params) {
		return expr{}, p.errorf(start, "function %s() expects %d argument(s), got %d", name, len(fn.Params), len(args))
	}
	call := &funcCall{fn: fn, kind: builtinKindOf(name, fn), args: make([]funcArg, len(args))}
	for i, a := range args {
		fa, err := p.toArg(a, fn.Params[i], argPos[i], name)
		if err != nil {
			return expr{}, err
		}
		call.args[i] = fa
	}
	switch call.kind {
	case builtinMatch, builtinSearch:
		// The pattern is nearly always a string literal; compile it once here
		// instead of on every call in the filter.
		if pat := args[1]; pat.kind == exprLiteral && pat.lit.Kind() == jsontext.KindString {
			call.reLiteral = true
			call.re, _ = compileIRegexp(pat.lit.str(), call.kind == builtinMatch)
		}
	case builtinValue:
		// The argument is nearly always a query; resolve it once here so
		// evaluation never has to build a nodelist for it.
		if a := args[0]; a.kind == exprQuery {
			call.valueQuery = a.query
		}
	}
	return expr{kind: exprFunc, call: call}, nil
}

// toLogical converts e for use as a test expression / LogicalType operand.
func (p *parser) toLogical(e expr, pos int) (logicalExpr, error) {
	switch e.kind {
	case exprLogical:
		return e.logical, nil
	case exprQuery:
		return existsExpr{q: e.query, singular: e.query.isSingular()}, nil
	case exprFunc:
		switch e.call.fn.result() {
		case LogicalType:
			return funcLogicalExpr{e.call}, nil
		case NodesType:
			return funcExistsExpr{e.call}, nil
		}
		return nil, p.errorf(pos, "result of %s() is ValueType and cannot be used as a test expression", e.call.fn.Name)
	}
	return nil, p.errorf(pos, "literal cannot be used as a test expression")
}

// toComparable converts e for use as an operand of a comparison.
func (p *parser) toComparable(e expr, pos int) (valueExpr, error) {
	switch e.kind {
	case exprLiteral:
		return literalExpr{e.lit}, nil
	case exprQuery:
		if !e.query.isSingular() {
			return nil, p.errorf(pos, "non-singular query is not comparable")
		}
		return singularQueryExpr{e.query}, nil
	case exprFunc:
		if r := e.call.fn.result(); r != ValueType {
			return nil, p.errorf(pos, "result of %s() is %v and is not comparable", e.call.fn.Name, r)
		}
		return funcValueExpr{e.call}, nil
	}
	return nil, p.errorf(pos, "logical expression is not comparable")
}

// toArg converts e into an argument for a parameter of type typ
// (RFC 9535 Section 2.4.3).
func (p *parser) toArg(e expr, typ Type, pos int, fname string) (funcArg, error) {
	switch typ {
	case ValueType:
		if e.kind == exprLogical {
			return funcArg{}, p.errorf(pos, "argument of %s() must be ValueType", fname)
		}
		v, err := p.toComparable(e, pos)
		if err != nil {
			return funcArg{}, err
		}
		return funcArg{typ: typ, value: v}, nil
	case LogicalType:
		if e.kind == exprLiteral {
			return funcArg{}, p.errorf(pos, "argument of %s() must be LogicalType", fname)
		}
		l, err := p.toLogical(e, pos)
		if err != nil {
			return funcArg{}, err
		}
		return funcArg{typ: typ, logical: l}, nil
	case NodesType:
		switch {
		case e.kind == exprQuery:
			return funcArg{typ: typ, nodes: queryNodesExpr{e.query}}, nil
		case e.kind == exprFunc && e.call.fn.result() == NodesType:
			return funcArg{typ: typ, nodes: funcNodesExpr{e.call}}, nil
		}
		return funcArg{}, p.errorf(pos, "argument of %s() must be NodesType (a query)", fname)
	}
	return funcArg{}, p.errorf(pos, "invalid parameter type %v", typ)
}

package jsonpath

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"math/bits"
	"reflect"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// Byte-slice evaluation.
//
// A simple query is evaluated while its input is validated, without a
// jsontext.Decoder or an intermediate token stream. Every input byte is scanned
// once on the usual path: unselected subtrees are only validated, Raw results
// borrow their input text, and only Values and Nodes results are materialized.
// This is the byte-oriented counterpart of streaming evaluation, not a third
// representation of JSON values. Queries outside byteSimpleQuery keep using the
// token stream or the in-memory walker.

// byteSelectorCapability describes how one selector can be evaluated on JSON
// bytes. Every selector implementation is registered, including unsupported
// ones, so adding a selector is an explicit execution-plan decision.
type byteSelectorCapability uint8

const (
	byteSelectorUnsupported byteSelectorCapability = iota
	byteSelectorName
	byteSelectorWildcard
	byteSelectorIndex
)

var byteSelectorCapabilities = map[reflect.Type]byteSelectorCapability{
	reflect.TypeFor[*nameSelector]():    byteSelectorName,
	reflect.TypeFor[wildcardSelector](): byteSelectorWildcard,
	reflect.TypeFor[*indexSelector]():   byteSelectorIndex,
	reflect.TypeFor[*sliceSelector]():   byteSelectorUnsupported,
	reflect.TypeFor[*filterSelector]():  byteSelectorUnsupported,
}

// byteSimpleQuery reports whether q can be evaluated by byteEvaluator. The
// first byte plan deliberately covers only selectors whose result order is
// document order and which need no backtracking: one name, non-negative index,
// or wildcard per child segment. Other selectors retain the general streamer.
func byteSimpleQuery(q *query) bool {
	if q.relative || len(q.segments) == 0 {
		return false
	}
	for _, seg := range q.segments {
		if seg.descendant || len(seg.selectors) != 1 {
			return false
		}
		sel := seg.selectors[0]
		capability, registered := byteSelectorCapabilities[reflect.TypeOf(sel)]
		if !registered {
			return false
		}
		switch capability {
		case byteSelectorName, byteSelectorWildcard:
		case byteSelectorIndex:
			index := sel.(*indexSelector).index
			if index < 0 || int64(int(index)) != index {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// maxDepth matches jsontext's maximum nesting depth.
const maxDepth = 10000

// errByteSyntax asks for the canonical error from jsontext. The fast scanner
// only classifies invalid input; on that cold path the general decoder reports
// the precise error and location instead of duplicating its diagnostics.
var errByteSyntax = errors.New("jsonpath: invalid JSON bytes")

// byteEvaluator validates and evaluates a simple query directly on data.
type byteEvaluator struct {
	data []byte
	at   int
	segs []*segment

	vd       valueDecoder
	names    []string // shared spill stack of per-object duplicate-name stages
	locs     locArena
	static   *location // precomputed path of a wholly static query, if any
	tail     int       // first static tail segment, whose location is built on a match
	complete bool      // the terminal operation requires validation after an early stop
	draining bool      // validating after an early stop, without producing results
	stopped  bool
	err      error
	produced int // results yielded before an error or early stop

	yield      func(Node, error) bool
	yieldValue func(*Value, error) bool
	yieldRaw   func(jsontext.Value, error) bool
}

// run evaluates one document. If a terminal operation stops at a result but
// still requires complete validation, result switches to draining at that exact
// position and the current parser stack continues. No input is scanned twice.
func (e *byteEvaluator) run(complete bool) error {
	e.complete = complete
	start := e.startLocation()
	e.eval(0, start, 0)
	if e.err == nil && (!e.stopped || e.draining) {
		e.at = rawSpace(e.data, e.at)
		if e.at != len(e.data) {
			e.err = errByteSyntax
		}
	}
	return e.err
}

func (e *byteEvaluator) startLocation() *location {
	if e.yield == nil || e.static != nil {
		return nil
	}
	return rootLocation
}

func (e *byteEvaluator) fail(err error) bool {
	e.err = err
	return false
}

// eval applies segment i to the value at e.at. loc is its location, or nil
// when paths are not tracked. depth is the number of open containers.
func (e *byteEvaluator) eval(i int, loc *location, depth int) bool {
	e.at = rawSpace(e.data, e.at)
	if e.at >= len(e.data) {
		return e.fail(errByteSyntax)
	}
	if i == len(e.segs) {
		return e.result(loc, depth)
	}
	seg := e.segs[i]
	switch sel := seg.selectors[0].(type) {
	case *nameSelector:
		if e.data[e.at] != '{' {
			return e.skipValue(depth)
		}
		return e.object(i, loc, depth)
	case wildcardSelector:
		switch e.data[e.at] {
		case '{':
			return e.object(i, loc, depth)
		case '[':
			return e.array(i, -1, loc, depth)
		default:
			return e.skipValue(depth)
		}
	case *indexSelector:
		if e.data[e.at] != '[' {
			return e.skipValue(depth)
		}
		return e.array(i, sel.index, loc, depth)
	}
	panic("jsonpath: invalid byte plan")
}

// result validates and returns the value at e.at. Raw results are borrowed;
// the other outputs are decoded in the same pass that validates the value.
func (e *byteEvaluator) result(loc *location, depth int) bool {
	start := e.at
	if e.yieldRaw != nil || e.draining {
		if !e.skipValue(depth) {
			return false
		}
		if e.draining {
			return true
		}
		return e.yieldText(e.data[start:e.at:e.at])
	}
	v, ok := e.decodeValue(depth)
	if !ok {
		if e.err != errByteSyntax {
			// ReadValue used to validate the whole selected value before its
			// numbers were converted. Revalidate it on this cold path so that a
			// later syntax error in the same value keeps that error precedence.
			semantic := e.err
			e.at, e.err = start, nil
			if e.skipValue(depth) {
				e.err = semantic
			}
		}
		return false
	}
	if e.static != nil {
		loc = e.static
	} else {
		for k := e.tail; k < len(e.segs); k++ {
			step, _ := staticStep(e.segs[k])
			if step.index == locNameIndex {
				loc = loc.child(&e.locs, step.text)
			} else {
				loc = loc.elem(&e.locs, step.index)
			}
		}
	}
	switch {
	case e.yieldValue != nil:
		e.produced++
		if !e.yieldValue(v, nil) {
			return e.stop()
		}
	default:
		e.produced++
		if !e.yield(Node{Value: v, loc: loc}, nil) {
			return e.stop()
		}
	}
	return true
}

// stop handles a consumer that stopped at a result. Complete terminal
// operations continue from the current parser stack with results disabled;
// All can stop immediately because its unread input need not be validated.
func (e *byteEvaluator) stop() bool {
	e.stopped = true
	if e.complete {
		e.draining = true
		return true
	}
	return false
}

func (e *byteEvaluator) yieldText(raw []byte) bool {
	e.produced++
	if !e.yieldRaw(raw, nil) {
		return e.stop()
	}
	return true
}

// object evaluates a name or wildcard segment on the object at e.at.
func (e *byteEvaluator) object(i int, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	wildcard := false
	var selector *nameSelector
	if s, ok := e.segs[i].selectors[0].(*nameSelector); ok {
		selector = s
	} else {
		wildcard = true
	}

	e.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			return true
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		e.at = rawSpace(e.data, e.at)

		selected := wildcard || selector != nil && key == selector.name
		if selected {
			cl := loc
			if loc != nil && i < e.tail {
				if wildcard {
					cl = loc.child(&e.locs, strings.Clone(key))
				} else {
					cl = loc.child(&e.locs, selector.name)
				}
			}
			if !e.eval(i+1, cl, depth+1) {
				return false
			}
		} else if !e.skipValue(depth + 1) {
			return false
		}

		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// array evaluates a wildcard or non-negative index segment on the array at
// e.at. wanted is -1 for the wildcard.
func (e *byteEvaluator) array(i int, wanted int64, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	for j := int64(0); ; j++ {
		e.at = rawSpace(e.data, e.at)
		if wanted < 0 || j == wanted {
			cl := loc
			if loc != nil && i < e.tail {
				cl = loc.elem(&e.locs, int(j))
			}
			if !e.eval(i+1, cl, depth+1) {
				return false
			}
		} else if !e.skipValue(depth + 1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// skipValue validates the value at e.at without materializing it.
func (e *byteEvaluator) skipValue(depth int) bool {
	e.at = rawSpace(e.data, e.at)
	if e.at >= len(e.data) {
		return e.fail(errByteSyntax)
	}
	switch e.data[e.at] {
	case 'n':
		return e.literal("null")
	case 't':
		return e.literal("true")
	case 'f':
		return e.literal("false")
	case '"':
		end, _, ok := scanJSONString(e.data, e.at)
		if !ok {
			return e.fail(errByteSyntax)
		}
		e.at = end
		return true
	case '{':
		return e.skipObject(depth)
	case '[':
		return e.skipArray(depth)
	default:
		end, ok := scanJSONNumber(e.data, e.at)
		if !ok {
			return e.fail(errByteSyntax)
		}
		e.at = end
		return true
	}
}

func (e *byteEvaluator) literal(text string) bool {
	if len(e.data)-e.at < len(text) || string(e.data[e.at:e.at+len(text)]) != text {
		return e.fail(errByteSyntax)
	}
	e.at += len(text)
	return true
}

func (e *byteEvaluator) skipObject(depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			return true
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		if !e.skipValue(depth + 1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

func (e *byteEvaluator) skipArray(depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	for {
		if !e.skipValue(depth + 1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// decodeValue validates and materializes the value at e.at.
func (e *byteEvaluator) decodeValue(depth int) (*Value, bool) {
	e.at = rawSpace(e.data, e.at)
	if e.at >= len(e.data) {
		e.fail(errByteSyntax)
		return nil, false
	}
	switch e.data[e.at] {
	case 'n':
		if !e.literal("null") {
			return nil, false
		}
		return nullValue, true
	case 't':
		if !e.literal("true") {
			return nil, false
		}
		return trueValue, true
	case 'f':
		if !e.literal("false") {
			return nil, false
		}
		return falseValue, true
	case '"':
		end, esc, ok := scanJSONString(e.data, e.at)
		if !ok {
			e.fail(errByteSyntax)
			return nil, false
		}
		v, err := e.vd.leafText(jsontext.KindString, e.vd.unquote(e.data[e.at:end], esc))
		e.at = end
		if err != nil {
			e.fail(err)
			return nil, false
		}
		return v, true
	case '[':
		return e.decodeArray(depth)
	case '{':
		return e.decodeObject(depth)
	default:
		end, ok := scanJSONNumber(e.data, e.at)
		if !ok {
			e.fail(errByteSyntax)
			return nil, false
		}
		v, err := e.vd.leafText(jsontext.KindNumber, e.data[e.at:end])
		e.at = end
		if err != nil {
			e.fail(err)
			return nil, false
		}
		return v, true
	}
}

func (e *byteEvaluator) decodeArray(depth int) (*Value, bool) {
	if depth >= maxDepth {
		e.fail(errByteSyntax)
		return nil, false
	}
	e.at++ // '['
	var stage stage[*Value]
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return e.vd.endArray(&stage), true
	}
	for {
		if !fitsLen(stage.n + 1) {
			e.fail(errValueTooLong)
			return nil, false
		}
		v, ok := e.decodeValue(depth + 1)
		if !ok {
			return nil, false
		}
		stage.add(&e.vd.elems, v)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			e.fail(errByteSyntax)
			return nil, false
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return e.vd.endArray(&stage), true
		default:
			e.fail(errByteSyntax)
			return nil, false
		}
	}
}

func (e *byteEvaluator) decodeObject(depth int) (*Value, bool) {
	if depth >= maxDepth {
		e.fail(errByteSyntax)
		return nil, false
	}
	e.at++ // '{'
	first := true
	var stage stage[Member]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				e.fail(errByteSyntax)
				return nil, false
			}
			e.at++
			return e.vd.endObject(&stage), true
		}
		first = false
		end, esc, ok := scanJSONString(e.data, e.at)
		if !ok {
			e.fail(errByteSyntax)
			return nil, false
		}
		key := e.vd.nameOf(e.vd.unquote(e.data[e.at:end], esc))
		e.at = end
		if duplicateName(stage.entries(e.vd.members), key, &seen, &bloom) {
			e.fail(errByteSyntax)
			return nil, false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			e.fail(errByteSyntax)
			return nil, false
		}
		e.at++
		if !fitsLen(stage.n + 1) {
			e.fail(errValueTooLong)
			return nil, false
		}
		v, ok := e.decodeValue(depth + 1)
		if !ok {
			return nil, false
		}
		stage.add(&e.vd.members, Member{Name: key, Value: v})
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			e.fail(errByteSyntax)
			return nil, false
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			return e.vd.endObject(&stage), true
		default:
			e.fail(errByteSyntax)
			return nil, false
		}
	}
}

// readName reads and validates an object name. Unescaped names borrow data for
// the duration of the object scan; escaped names are unquoted into their own
// allocation. Result locations clone the name before retaining it.
func (e *byteEvaluator) readName() (string, bool) {
	start := e.at
	end, esc, ok := scanJSONString(e.data, start)
	if !ok {
		e.fail(errByteSyntax)
		return "", false
	}
	e.at = end
	q := e.data[start:end]
	if !esc {
		body := q[1 : len(q)-1]
		if len(body) == 0 {
			return "", true
		}
		return unsafe.String(&body[0], len(body)), true
	}
	name, err := jsontext.AppendUnquote(nil, q)
	if err != nil {
		e.fail(errByteSyntax)
		return "", false
	}
	if len(name) == 0 {
		return "", true
	}
	return unsafe.String(&name[0], len(name)), true
}

func (e *byteEvaluator) popNames(stage *stage[string]) {
	if stage.n > len(stage.small) {
		clear(e.names[stage.start:])
		e.names = e.names[:stage.start]
	}
}

// SWAR (SIMD within a register) helpers. They examine eight input bytes at a
// time, which is what makes validating a document with long strings and names
// cheap: the per-byte work of scanJSONString then only happens for the bytes
// that need it.
const (
	swarOne    = 0x0101010101010101
	swarHigh   = 0x8080808080808080
	swarQuote  = 0x2222222222222222 // '"'
	swarEscape = 0x5c5c5c5c5c5c5c5c // '\\'
	swarSpace  = 0x2020202020202020 // 0x20
)

// stringSpecial returns a word whose byte i has its high bit set when byte i of
// w is one of the bytes scanJSONString handles one by one: a quote, a
// backslash, a control byte, or a non-ASCII byte. The lowest set bit, divided
// by eight, is the offset in w of the first such byte.
//
// Each test is exact for the bytes it targets, and a borrow only propagates to
// higher bytes, so no bit is ever set below the first special byte.
func stringSpecial(w uint64) uint64 {
	quote := w ^ swarQuote
	escape := w ^ swarEscape
	// Bytes below 0x20 borrow when 0x20 is subtracted from them. Non-ASCII
	// bytes already have their high bit set in w, so the two can be combined.
	return (quote-swarOne)&^quote&swarHigh |
		(escape-swarOne)&^escape&swarHigh |
		(w|(w-swarSpace))&swarHigh
}

// scanJSONString returns the end of the string at start and whether it has an
// escape. It validates JSON escapes, control characters and UTF-8, unlike
// rawStringEnd, whose input was already validated by jsontext.
func scanJSONString(data []byte, start int) (end int, escaped, ok bool) {
	if start >= len(data) || data[start] != '"' {
		return start, false, false
	}
	n := len(data)
	i := start + 1
	for i < n {
		// Skip the ordinary ASCII bytes eight at a time. When the word holds a
		// special byte, jump straight to the first one instead of walking to
		// it.
		if i+8 <= n {
			m := stringSpecial(binary.LittleEndian.Uint64(data[i:]))
			if m == 0 {
				i += 8
				continue
			}
			i += bits.TrailingZeros64(m) >> 3
		}
		c := data[i]
		switch {
		case c == '"':
			return i + 1, escaped, true
		case c == '\\':
			escaped = true
			i++
			if i >= n {
				return start, false, false
			}
			switch data[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				value, valid := scanHex4(data, i+1)
				if !valid {
					return start, false, false
				}
				switch {
				case value >= 0xd800 && value <= 0xdbff:
					// A high surrogate must be immediately followed by an
					// escaped low surrogate, as required by jsontext.
					if i+10 >= n || data[i+5] != '\\' || data[i+6] != 'u' {
						return start, false, false
					}
					low, valid := scanHex4(data, i+7)
					if !valid || low < 0xdc00 || low > 0xdfff {
						return start, false, false
					}
					i += 10
				case value >= 0xdc00 && value <= 0xdfff:
					return start, false, false
				default:
					i += 4
				}
			default:
				return start, false, false
			}
		case c < 0x20:
			return start, false, false
		case c >= utf8.RuneSelf:
			// Validate the run of non-ASCII bytes on its own: ASCII bytes
			// cannot be part of a multi-byte rune, so this avoids validating
			// the whole string again at the closing quote.
			runStart := i
			for i+1 < n && data[i+1] >= utf8.RuneSelf {
				i++
			}
			if !utf8.Valid(data[runStart : i+1]) {
				return start, false, false
			}
		}
		i++
	}
	return start, false, false
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func scanHex4(data []byte, start int) (uint16, bool) {
	if start < 0 || start+4 > len(data) {
		return 0, false
	}
	var value uint16
	for _, c := range data[start : start+4] {
		if !isHex(c) {
			return 0, false
		}
		value <<= 4
		switch {
		case c <= '9':
			value |= uint16(c - '0')
		case c <= 'F':
			value |= uint16(c-'A') + 10
		default:
			value |= uint16(c-'a') + 10
		}
	}
	return value, true
}

// scanJSONNumber returns the end of the JSON number at start. Its caller
// checks the following delimiter, so a non-number suffix is rejected there.
func scanJSONNumber(data []byte, start int) (int, bool) {
	i := start
	if i < len(data) && data[i] == '-' {
		i++
	}
	if i >= len(data) {
		return start, false
	}
	switch c := data[i]; {
	case c == '0':
		i++
	case c >= '1' && c <= '9':
		for i++; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		}
	default:
		return start, false
	}
	if i < len(data) && data[i] == '.' {
		i++
		first := i
		for ; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		}
		if i == first {
			return start, false
		}
	}
	if i < len(data) && (data[i] == 'e' || data[i] == 'E') {
		i++
		if i < len(data) && (data[i] == '+' || data[i] == '-') {
			i++
		}
		first := i
		for ; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		}
		if i == first {
			return start, false
		}
	}
	return i, true
}

package jsonpath

import (
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"math/bits"
	"unicode/utf8"
	"unsafe"
)

// This file is the byte-oriented JSON kernel. It validates JSON text, skips
// unselected values, locates validated raw spans, and materializes Values. It
// deliberately knows nothing about JSONPath selectors or query execution, so
// both ParseJSON and the byte query evaluator build on the same implementation.

// maxDepth matches jsontext's maximum nesting depth.
const maxDepth = 10000

// errByteSyntax asks for the canonical error from jsontext. The fast scanner
// only classifies invalid input; on that cold path the general decoder reports
// the precise error and location instead of duplicating its diagnostics.
var errByteSyntax = errors.New("jsonpath: invalid JSON bytes")

// jsonDecoder validates and decodes one JSON text held in data. The zero value
// is ready to use with data set. Query evaluation embeds it so that query
// execution can advance over validated spans without depending on a second
// JSON scanner.
type jsonDecoder struct {
	data []byte
	at   int
	vd   valueDecoder
	// names is the shared spill stack of per-object duplicate-name stages.
	names []string
	err   error
	// checkRange makes skipValue check the range of every number as well as
	// validating the text. rangeErr records the first out-of-range number and
	// validation continues, so that a syntax error later in the input still
	// takes precedence, as it does when the fallback path decodes the subtree.
	checkRange bool
	rangeErr   bool
	// indexDepth is nonzero during a validation pass that records large
	// container ends. Offsets are absolute in data and scoped to that value.
	indexDepth    int
	containerEnds map[int]int
}

// Shallow containers can be rescanned only a bounded number of times. Only
// index deeper spans, and let short spans use the bounded raw scan rather than
// growing a table for every object or array in a large document.
const (
	containerIndexDepth = 8
	containerIndexBytes = 128
)

func (d *jsonDecoder) indexContainer(start, depth int) {
	if d.indexDepth == 0 || depth < d.indexDepth || d.at-start < containerIndexBytes {
		return
	}
	if d.containerEnds == nil {
		d.containerEnds = make(map[int]int)
	}
	d.containerEnds[start] = d.at
}

func (d *jsonDecoder) fail(err error) bool {
	d.err = err
	return false
}

// rangeAt checks the numbers of the validated value starting at i and returns
// the index right after it, reporting whether all numbers fit in a float64.
// Unlike skipping or decoding, it does not revalidate syntax.
func (d *jsonDecoder) rangeAt(i, end int) (int, bool) {
	next, ok := rawRangeAt(d.data, i, end)
	if !ok {
		d.err = ErrNumberOutOfRange
	}
	return next, ok
}

func rawRangeAt(b []byte, i, end int) (int, bool) {
	switch b[i] {
	case '"':
		s, _ := rawStringEnd(b, i)
		return s, true
	case 'n', 't', 'f':
		return rawValueEnd(b, i), true
	case '[':
		i = rawSpace(b, i+1)
		if b[i] == ']' {
			return i + 1, true
		}
		for {
			next, ok := rawRangeAt(b, i, end)
			if !ok {
				return 0, false
			}
			i = rawSpace(b, next)
			if b[i] == ',' {
				i = rawSpace(b, i+1)
				continue
			}
			return i + 1, true
		}
	case '{':
		i = rawSpace(b, i+1)
		if b[i] == '}' {
			return i + 1, true
		}
		for {
			nameEnd, _ := rawStringEnd(b, i)
			i = rawSpace(b, rawSpace(b, nameEnd)+1)
			next, ok := rawRangeAt(b, i, end)
			if !ok {
				return 0, false
			}
			i = rawSpace(b, next)
			if b[i] == ',' {
				i = rawSpace(b, i+1)
				continue
			}
			return i + 1, true
		}
	default:
		// An integer of at most 15 digits denotes an exact finite float64, so
		// it can be accepted without parsing it again.
		j := i
		if b[j] == '-' {
			j++
		}
		digits := j
		for j < end && b[j] >= '0' && b[j] <= '9' {
			j++
		}
		if j-digits <= 15 {
			if j >= end {
				return j, true
			}
			switch b[j] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				return j, true
			}
		}
		j = i
		for j < end {
			switch c := b[j]; {
			case '0' <= c && c <= '9', c == '-', c == '+', c == '.', c == 'e', c == 'E':
				j++
			default:
				goto numberDone
			}
		}
	numberDone:
		if _, ok := numberValue(unsafe.String(&b[i], j-i)); !ok {
			return 0, false
		}
		return j, true
	}
}

// skipValue validates the value at d.at without materializing it.
func (d *jsonDecoder) skipValue(depth int) bool {
	d.at = rawSpace(d.data, d.at)
	if d.at >= len(d.data) {
		return d.fail(errByteSyntax)
	}
	switch d.data[d.at] {
	case 'n':
		return d.literal("null")
	case 't':
		return d.literal("true")
	case 'f':
		return d.literal("false")
	case '"':
		end, _, ok := scanJSONString(d.data, d.at)
		if !ok {
			return d.fail(errByteSyntax)
		}
		d.at = end
		return true
	case '{', '[':
		start := d.at
		var ok bool
		if d.data[start] == '{' {
			ok = d.skipObject(depth)
		} else {
			ok = d.skipArray(depth)
		}
		if ok {
			d.indexContainer(start, depth)
		}
		return ok
	default:
		start := d.at
		end, ok := scanJSONNumber(d.data, start)
		if !ok {
			return d.fail(errByteSyntax)
		}
		if d.checkRange && !d.rangeErr {
			if _, ok := numberValue(unsafe.String(&d.data[start], end-start)); !ok {
				d.rangeErr = true
			}
		}
		d.at = end
		return true
	}
}

func (d *jsonDecoder) literal(text string) bool {
	if len(d.data)-d.at < len(text) || string(d.data[d.at:d.at+len(text)]) != text {
		return d.fail(errByteSyntax)
	}
	d.at += len(text)
	return true
}

func (d *jsonDecoder) skipObject(depth int) bool {
	if depth >= maxDepth {
		return d.fail(errByteSyntax)
	}
	d.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		d.at = rawSpace(d.data, d.at)
		if d.at < len(d.data) && d.data[d.at] == '}' {
			if !first {
				return d.fail(errByteSyntax)
			}
			d.at++
			d.popNames(&stage)
			return true
		}
		first = false
		key, ok := d.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(d.names), key, &seen, &bloom) {
			return d.fail(errByteSyntax)
		}
		stage.add(&d.names, key)
		d.at = rawSpace(d.data, d.at)
		if d.at >= len(d.data) || d.data[d.at] != ':' {
			return d.fail(errByteSyntax)
		}
		d.at++
		if !d.skipValue(depth + 1) {
			return false
		}
		d.at = rawSpace(d.data, d.at)
		if d.at >= len(d.data) {
			return d.fail(errByteSyntax)
		}
		switch d.data[d.at] {
		case ',':
			d.at++
		case '}':
			d.at++
			d.popNames(&stage)
			return true
		default:
			return d.fail(errByteSyntax)
		}
	}
}

func (d *jsonDecoder) skipArray(depth int) bool {
	if depth >= maxDepth {
		return d.fail(errByteSyntax)
	}
	d.at++ // '['
	d.at = rawSpace(d.data, d.at)
	if d.at < len(d.data) && d.data[d.at] == ']' {
		d.at++
		return true
	}
	for {
		if !d.skipValue(depth + 1) {
			return false
		}
		d.at = rawSpace(d.data, d.at)
		if d.at >= len(d.data) {
			return d.fail(errByteSyntax)
		}
		switch d.data[d.at] {
		case ',':
			d.at++
		case ']':
			d.at++
			return true
		default:
			return d.fail(errByteSyntax)
		}
	}
}

// decodeValue validates and materializes the value at d.at.
func (d *jsonDecoder) decodeValue(depth int) (*Value, bool) {
	d.at = rawSpace(d.data, d.at)
	if d.at >= len(d.data) {
		d.fail(errByteSyntax)
		return nil, false
	}
	switch d.data[d.at] {
	case 'n':
		if !d.literal("null") {
			return nil, false
		}
		return nullValue, true
	case 't':
		if !d.literal("true") {
			return nil, false
		}
		return trueValue, true
	case 'f':
		if !d.literal("false") {
			return nil, false
		}
		return falseValue, true
	case '"':
		end, esc, ok := scanJSONString(d.data, d.at)
		if !ok {
			d.fail(errByteSyntax)
			return nil, false
		}
		v, err := d.vd.leafText(jsontext.KindString, d.vd.unquote(d.data[d.at:end], esc))
		d.at = end
		if err != nil {
			d.fail(err)
			return nil, false
		}
		return v, true
	case '[':
		return d.decodeArray(depth)
	case '{':
		return d.decodeObject(depth)
	default:
		end, ok := scanJSONNumber(d.data, d.at)
		if !ok {
			d.fail(errByteSyntax)
			return nil, false
		}
		v, err := d.vd.leafText(jsontext.KindNumber, d.data[d.at:end])
		d.at = end
		if err != nil {
			d.fail(err)
			return nil, false
		}
		return v, true
	}
}

func (d *jsonDecoder) decodeArray(depth int) (*Value, bool) {
	if depth >= maxDepth {
		d.fail(errByteSyntax)
		return nil, false
	}
	d.at++ // '['
	var stage stage[*Value]
	d.at = rawSpace(d.data, d.at)
	if d.at < len(d.data) && d.data[d.at] == ']' {
		d.at++
		return d.vd.endArray(&stage), true
	}
	for {
		if !fitsLen(stage.n + 1) {
			d.fail(errValueTooLong)
			return nil, false
		}
		v, ok := d.decodeValue(depth + 1)
		if !ok {
			return nil, false
		}
		stage.add(&d.vd.elems, v)
		d.at = rawSpace(d.data, d.at)
		if d.at >= len(d.data) {
			d.fail(errByteSyntax)
			return nil, false
		}
		switch d.data[d.at] {
		case ',':
			d.at++
		case ']':
			d.at++
			return d.vd.endArray(&stage), true
		default:
			d.fail(errByteSyntax)
			return nil, false
		}
	}
}

func (d *jsonDecoder) decodeObject(depth int) (*Value, bool) {
	if depth >= maxDepth {
		d.fail(errByteSyntax)
		return nil, false
	}
	d.at++ // '{'
	first := true
	var stage stage[Member]
	var seen map[string]struct{}
	var bloom uint64
	for {
		d.at = rawSpace(d.data, d.at)
		if d.at < len(d.data) && d.data[d.at] == '}' {
			if !first {
				d.fail(errByteSyntax)
				return nil, false
			}
			d.at++
			return d.vd.endObject(&stage), true
		}
		first = false
		end, esc, ok := scanJSONString(d.data, d.at)
		if !ok {
			d.fail(errByteSyntax)
			return nil, false
		}
		key := d.vd.nameOf(d.vd.unquote(d.data[d.at:end], esc))
		d.at = end
		if duplicateName(stage.entries(d.vd.members), key, &seen, &bloom) {
			d.fail(errByteSyntax)
			return nil, false
		}
		d.at = rawSpace(d.data, d.at)
		if d.at >= len(d.data) || d.data[d.at] != ':' {
			d.fail(errByteSyntax)
			return nil, false
		}
		d.at++
		if !fitsLen(stage.n + 1) {
			d.fail(errValueTooLong)
			return nil, false
		}
		v, ok := d.decodeValue(depth + 1)
		if !ok {
			return nil, false
		}
		stage.add(&d.vd.members, Member{Name: key, Value: v})
		d.at = rawSpace(d.data, d.at)
		if d.at >= len(d.data) {
			d.fail(errByteSyntax)
			return nil, false
		}
		switch d.data[d.at] {
		case ',':
			d.at++
		case '}':
			d.at++
			return d.vd.endObject(&stage), true
		default:
			d.fail(errByteSyntax)
			return nil, false
		}
	}
}

// readName reads and validates an object name. Unescaped names borrow data for
// the duration of the object scan; escaped names are unquoted into their own
// allocation. Query result locations clone the name before retaining it.
func (d *jsonDecoder) readName() (string, bool) {
	start := d.at
	end, esc, ok := scanJSONString(d.data, start)
	if !ok {
		d.fail(errByteSyntax)
		return "", false
	}
	d.at = end
	q := d.data[start:end]
	if !esc {
		body := q[1 : len(q)-1]
		if len(body) == 0 {
			return "", true
		}
		return unsafe.String(&body[0], len(body)), true
	}
	name, err := jsontext.AppendUnquote(nil, q)
	if err != nil {
		d.fail(errByteSyntax)
		return "", false
	}
	if len(name) == 0 {
		return "", true
	}
	return unsafe.String(&name[0], len(name)), true
}

func (d *jsonDecoder) popNames(stage *stage[string]) {
	if stage.n > len(stage.small) {
		clear(d.names[stage.start:])
		d.names = d.names[:stage.start]
	}
}

// rawSpace returns the index of the first byte of b from i on that is not
// JSON whitespace.
func rawSpace(b []byte, i int) int {
	// Testing for a byte above ' ' in the loop condition keeps the function
	// small enough for rawNext to inline it: the delimiter or value that
	// follows a value is above ' ', so most calls leave the loop at once.
	for ; i < len(b) && b[i] <= ' '; i++ {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
		default:
			return i
		}
	}
	return i
}

// rawNext returns the index of the next element or member after a value of a
// container that ends at b[i], or of the end of the container: the comma
// between them and the whitespace around it are skipped.
func rawNext(b []byte, i int) int {
	if i = rawSpace(b, i); b[i] == ',' {
		i = rawSpace(b, i+1)
	}
	return i
}

// shortString is the number of bytes of a string that rawStringEnd scans
// byte by byte before falling back to IndexByte.
const shortString = 32

// rawStringEnd returns the index right after the validated JSON string that
// starts at b[i], and reports whether its content may differ from its text
// (see valueDecoder.unquote): it may when the string has an escape sequence,
// or a non-ASCII byte, which is invalid UTF-8 if the decoder allows that.
//
// Most strings are short, and a byte loop finds their end faster than the
// calls of IndexByte, which only pay off on longer strings. Those are
// reported as possibly different, which only costs unquote a check.
func rawStringEnd(b []byte, i int) (int, bool) {
	esc := false
	for j, n := i+1, min(len(b), i+1+shortString); j < n; j++ {
		switch c := b[j]; {
		case c == '"':
			return j + 1, esc
		case c == '\\':
			esc = true
			j++ // the escaped byte
		case c >= utf8.RuneSelf:
			esc = true
		}
	}
	for i++; ; {
		j := i + bytes.IndexByte(b[i:], '"')
		// The quote ends the string unless an odd number of backslashes
		// escapes it. The run cannot extend before i, which follows a quote.
		k := j
		for k > i && b[k-1] == '\\' {
			k--
		}
		if (j-k)%2 == 0 {
			return j + 1, true
		}
		i = j + 1
	}
}

// rawNumberEnd returns the index right after the validated JSON number that
// starts at b[i].
func rawNumberEnd(b []byte, i int) int {
	for ; i < len(b); i++ {
		switch c := b[i]; {
		case '0' <= c && c <= '9', c == '-', c == '+', c == '.', c == 'e', c == 'E':
		default:
			return i
		}
	}
	return i
}

// rawValueEnd returns the index right after the validated JSON value that
// starts at b[i], without decoding it.
func rawValueEnd(b []byte, i int) int {
	switch b[i] {
	case 'n', 't':
		return i + 4
	case 'f':
		return i + 5
	case '"':
		end, _ := rawStringEnd(b, i)
		return end
	case '[', '{':
		depth := 0
		for {
			switch b[i] {
			case '"':
				i, _ = rawStringEnd(b, i)
				continue
			case '[', '{':
				depth++
			case ']', '}':
				if depth--; depth == 0 {
					return i + 1
				}
			}
			i++
		}
	}
	return rawNumberEnd(b, i)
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

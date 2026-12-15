package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"unicode/utf8"
)

// direct applies the singular segments tail, which end the streamed segments,
// to the next value of a buffered decoder, which is located at loc.
//
// The value is read as text, which the decoder validates with a byte scan, and
// the descendant the chain selects is found in that text by bytes. Neither the
// value nor its other members are decoded, and the selected descendant is
// decoded only when it is not yielded as text (see final).
func (s *streamer) direct(tail []streamPlan, loc *location) bool {
	if k := s.dec.PeekKind(); k != tail[0].kind() {
		// The first selector selects nothing from this value.
		return s.skip()
	}
	raw, err := s.dec.ReadValue()
	if err != nil {
		return s.fail(err)
	}
	at, cl, ok := s.tailAt(raw, tail, loc)
	if !ok {
		return true
	}
	if s.final(len(s.plans)) {
		// raw is valid only until the next read, so the text of the result is
		// taken from the input, see readRaw.
		end := rawValueEnd(raw, at)
		off := s.dec.InputOffset() - int64(len(raw))
		return s.yieldText(s.input[off+int64(at) : off+int64(end) : off+int64(end)])
	}
	v, _, err := s.vd.rawValue(raw, at)
	if err != nil {
		return s.fail(err)
	}
	return s.emit(v, cl, len(s.plans))
}

// tailAt locates the descendant that a singular tail selects in validated raw:
// it returns the index of the descendant in raw and its location, or reports
// that the tail selects nothing.
func (s *streamer) tailAt(raw []byte, tail []streamPlan, loc *location) (int, *location, bool) {
	at := 0
	for k := range tail {
		p := &tail[k]
		var next int
		var ok bool
		if p.names.keys != nil {
			if raw[at] != '{' {
				return 0, nil, false
			}
			next, ok = s.vd.findMember(raw, at, p.names.keys[0])
		} else {
			if raw[at] != '[' {
				return 0, nil, false
			}
			next, ok = findElem(raw, at, p.indexes.keys[0])
		}
		if !ok {
			return 0, nil, false
		}
		at = next
	}
	return at, s.tailLoc(tail, loc), true
}

// tailValue decodes the descendant that tail selects in validated raw, and
// returns it with its location, or nil if the tail selects nothing.
func (s *streamer) tailValue(raw []byte, tail []streamPlan, loc *location) (*Value, *location, error) {
	at, loc, ok := s.tailAt(raw, tail, loc)
	if !ok {
		return nil, nil, nil
	}
	v, _, err := s.vd.rawValue(raw, at)
	return v, loc, err
}

// stepLoc returns the location of the child of loc that p selects: the plan
// must be a name or index plan, as in a singular tail.
func (s *streamer) stepLoc(p *streamPlan, loc *location) *location {
	if p.names.keys != nil {
		return loc.child(&s.locs, p.names.keys[0])
	}
	return loc.elem(&s.locs, int(p.indexes.keys[0]))
}

// tailLoc returns the location reached from loc through a singular tail.
func (s *streamer) tailLoc(tail []streamPlan, loc *location) *location {
	if loc == nil {
		return nil
	}
	for k := range tail {
		loc = s.stepLoc(&tail[k], loc)
	}
	return loc
}

// kind returns the kind of value that the singular plan p selects from.
func (p *streamPlan) kind() jsontext.Kind {
	if p.names.keys != nil {
		return jsontext.KindBeginObject
	}
	return jsontext.KindBeginArray
}

// findMember returns the index in raw, the validated text of an object that
// starts at raw[at], of the value of its first member named name.
func (d *valueDecoder) findMember(raw []byte, at int, name string) (int, bool) {
	for i := rawSpace(raw, at+1); raw[i] != '}'; i = rawNext(raw, i) {
		nameEnd, esc := rawStringEnd(raw, i)
		n := d.unquote(raw[i:nameEnd], esc)
		i = rawSpace(raw, rawSpace(raw, nameEnd)+1) // past the colon
		if string(n) == name {
			return i, true
		}
		i = rawValueEnd(raw, i)
	}
	return 0, false
}

// findElem returns the index in raw, the validated text of an array that
// starts at raw[at], of its element at index idx.
func findElem(raw []byte, at int, idx int64) (int, bool) {
	i := rawSpace(raw, at+1)
	for j := int64(0); raw[i] != ']'; j++ {
		if j == idx {
			return i, true
		}
		i = rawNext(raw, rawValueEnd(raw, i))
	}
	return 0, false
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

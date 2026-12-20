package jsonpath

import "encoding/json/jsontext"

// direct applies the singular segments tail, which end the streamed segments,
// to the next value of a buffered decoder, which is located at loc.
//
// The value is read as text, which the decoder validates with a byte scan, and
// the descendant the chain selects is found in that text by bytes. Neither the
// value nor its other members are decoded, and the selected descendant is
// decoded only when it is not yielded as text (see final).
func (s *streamer) direct(tail []segmentPlan, loc *location) bool {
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
	if s.final(s.prefix) {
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
	return s.emit(v, cl, s.prefix)
}

// tailAt locates the descendant that a singular tail selects in validated raw:
// it returns the index of the descendant in raw and its location, or reports
// that the tail selects nothing.
func (s *streamer) tailAt(raw []byte, tail []segmentPlan, loc *location) (int, *location, bool) {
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
func (s *streamer) tailValue(raw []byte, tail []segmentPlan, loc *location) (*Value, *location, error) {
	at, loc, ok := s.tailAt(raw, tail, loc)
	if !ok {
		return nil, nil, nil
	}
	v, _, err := s.vd.rawValue(raw, at)
	return v, loc, err
}

// stepLoc returns the location of the child of loc that p selects: the plan
// must be a name or index plan, as in a singular tail.
func (s *streamer) stepLoc(p *segmentPlan, loc *location) *location {
	if p.names.keys != nil {
		return loc.child(&s.locs, p.names.keys[0])
	}
	return loc.elem(&s.locs, int(p.indexes.keys[0]))
}

// tailLoc returns the location reached from loc through a singular tail.
func (s *streamer) tailLoc(tail []segmentPlan, loc *location) *location {
	if loc == nil {
		return nil
	}
	for k := range tail {
		loc = s.stepLoc(&tail[k], loc)
	}
	return loc
}

// kind returns the kind of value that the singular plan p selects from.
func (p *segmentPlan) kind() jsontext.Kind {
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

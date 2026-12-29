package jsonpath

import (
	"slices"
	"unsafe"
)

func (p *filterPlan) addStatic(node int32, segs []*segment) int32 {
	for _, seg := range segs {
		step, ok := staticStep(seg)
		if !ok {
			return 0
		}
		node = p.add(node, step.text, step.index)
	}
	return node
}

func (p *filterPlan) addLeaves(pred *streamPredicate) bool {
	if pred.terms != nil {
		for i := range pred.terms {
			if !p.addLeaves(&pred.terms[i]) {
				return false
			}
		}
		return true
	}
	node := p.addStatic(p.add(0, pred.name, locNameIndex), pred.tail)
	if node == 0 {
		return false
	}
	pred.slot = p.leaves
	p.leaves++
	pred.next = p.nodes[node].leaf
	p.nodes[node].leaf = pred
	return true
}

func validateRawValueRange(b []byte, start, end int) bool {
	_, ok := rawRangeAt(b, start, end)
	return ok
}

// Decode composite hits in the result arena to amortize member/element
// storage across candidates. Scalars already use the decoder's slabs.
func (d *valueDecoder) filterResult(raw []byte) (*Value, error) {
	composite := raw[0] == '{' || raw[0] == '['
	if composite {
		d.beginScope()
	}
	v, _, err := d.rawValue(raw, 0)
	if composite {
		d.endScope(err == nil)
	}
	return v, err
}

type rawState struct{ present, match bool }

// A scan over stable bytes records offsets and lets the logical expression
// short-circuit comparisons. Decoder member text expires on the next read:
// in that mode compare immediately and keep only booleans and the result text.
type filterScan struct {
	plan   *filterPlan
	d      *valueDecoder
	spans  []valueSpan
	states []rawState
	result valueSpan
	// Keep this a flag: returning an error field from the scan makes the
	// compiler treat its decoder pointer as escaping through that error.
	tooLong bool
}

func (s *filterScan) record(raw []byte, node int32, start, end int) {
	if int(node) == s.plan.result {
		s.result = valueSpan{start, end}
	}
	// The borrowed scalar views below use Value's uint32 length. Check
	// before short-circuiting, as decoding the field would do.
	if !fitsLen(end - start) {
		switch raw[start] {
		case '"':
			if !fitsLen(len(s.d.unquote(raw[start:end], true))) {
				s.tooLong = true
				return
			}
		case '{', '[':
		default:
			s.tooLong = true
			return
		}
	}
	for leaf := s.plan.nodes[node].leaf; leaf != nil; leaf = leaf.next {
		if s.states != nil {
			s.states[leaf.slot] = rawState{present: true, match: leaf.rawMatch(s.d, raw[start:end])}
		} else {
			s.spans[leaf.slot] = valueSpan{start, end}
		}
	}
}

// Duplicate members still undergo range validation, but only the first can
// resolve a singular query, even when a deeper step on that member is absent.
func (s *filterScan) first(base int, node int32) bool {
	if node == 0 || slices.Contains(s.d.projSeen[base:], node) {
		return false
	}
	s.d.projSeen = append(s.d.projSeen, node)
	return true
}

// extract returns the end offset, so a deep projection never repeatedly
// skips the same nested subtree. Range checking is done at the member root.
func (s *filterScan) extract(raw []byte, at int, node int32) int {
	end := at
	switch {
	case s.plan.nodes[node].first == 0:
		end = rawValueEnd(raw, at)
	case raw[at] == '{':
		base := len(s.d.projSeen)
		i := rawSpace(raw, at+1)
		for ; raw[i] != '}'; i = rawNext(raw, i) {
			j, esc := rawStringEnd(raw, i)
			child := s.plan.child(node, s.d.unquote(raw[i:j], esc), locNameIndex)
			i = rawSpace(raw, rawSpace(raw, j)+1)
			if s.first(base, child) {
				i = s.extract(raw, i, child)
			} else {
				i = rawValueEnd(raw, i)
			}
		}
		s.d.projSeen = s.d.projSeen[:base]
		end = i + 1
	case raw[at] == '[':
		i := rawSpace(raw, at+1)
		for j := 0; raw[i] != ']'; j++ {
			if child := s.plan.child(node, nil, j); child != 0 {
				i = s.extract(raw, i, child)
			} else {
				i = rawValueEnd(raw, i)
			}
			i = rawNext(raw, i)
		}
		end = i + 1
	default:
		end = rawValueEnd(raw, at)
	}
	s.record(raw, node, at, end)
	return end
}

func (s *filterScan) member(raw []byte, node int32, start, end int) {
	if s.plan.nodes[node].first == 0 {
		s.record(raw, node, start, end)
	} else {
		s.extract(raw, start, node)
	}
}

// Validate the same top-level members as the decoded path, including result
// fields of rejected candidates and terms skipped by logical short-circuiting.
func (s *filterScan) testObject(raw []byte, pred *streamPredicate, all bool) (bool, error) {
	s.d.projSeen = s.d.projSeen[:0]
	clear(s.spans)
	for i := rawSpace(raw, 1); raw[i] != '}'; i = rawNext(raw, i) {
		j, esc := rawStringEnd(raw, i)
		child := s.plan.child(0, s.d.unquote(raw[i:j], esc), locNameIndex)
		start := rawSpace(raw, rawSpace(raw, j)+1)
		if all || child != 0 {
			var ok bool
			i, ok = rawRangeAt(raw, start, len(raw))
			if !ok {
				return false, ErrNumberOutOfRange
			}
		} else {
			i = rawValueEnd(raw, start)
		}
		if s.first(0, child) {
			s.member(raw, child, start, i)
			if s.tooLong {
				return false, errValueTooLong
			}
		}
	}
	return pred.test(func(leaf *streamPredicate) bool {
		sp := s.spans[leaf.slot]
		return leaf.rawMatch(s.d, raw[sp.start:sp.end])
	}), nil
}

// Scalar views borrow decoder bytes only for the duration of compare. Use
// the ordinary evaluator's equality, ordering and exact decimal semantics.
func (p *streamPredicate) rawMatch(d *valueDecoder, raw []byte) bool {
	if p.exists {
		return len(raw) != 0
	}
	if len(raw) == 0 {
		return p.op == opNe
	}
	var v *Value
	switch raw[0] {
	case '{', '[':
		return p.op == opNe // literals are scalar
	case 't', 'f':
		v = Bool(raw[0] == 't')
	case 'n':
		v = Null()
	case '"':
		body := d.unquote(raw, true)
		v = newString(unsafe.String(unsafe.SliceData(body), len(body)))
	default:
		text := unsafe.String(&raw[0], len(raw))
		f, _ := numberValue(text) // already range checked
		v = newNumber(text, f)
	}
	return p.matches(v)
}

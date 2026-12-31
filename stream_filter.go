package jsonpath

import "encoding/json/jsontext"

// A simple predicate tests a singular relative path against a scalar literal,
// tests its existence, or combines such tests with logical operators.
type streamPredicate struct {
	name    string
	tail    []*segment
	literal *Value
	op      cmpOp
	exists  bool
	reverse bool
	negate  bool
	and     bool
	terms   []streamPredicate

	slot int
	next *streamPredicate // another leaf on the same projection node
}

func simplePredicate(e logicalExpr) *streamPredicate {
	switch e := e.(type) {
	case notExpr:
		if p := simplePredicate(e.x); p != nil {
			p.negate = !p.negate
			return p
		}
	case andExpr:
		return simpleTerms(e, true)
	case orExpr:
		return simpleTerms(e, false)
	case existsExpr:
		if e.singular {
			return simpleQuery(e.q, &streamPredicate{exists: true})
		}
	case compareExpr:
		if left, ok := e.left.(singularQueryExpr); ok {
			if right, ok := e.right.(literalExpr); ok {
				return simpleQuery(left.q, &streamPredicate{op: e.op, literal: right.v})
			}
		} else if left, ok := e.left.(literalExpr); ok {
			if right, ok := e.right.(singularQueryExpr); ok {
				return simpleQuery(right.q, &streamPredicate{op: e.op, literal: left.v, reverse: true})
			}
		}
	}
	return nil
}

func simpleTerms(e []logicalExpr, and bool) *streamPredicate {
	if len(e) == 1 {
		return simplePredicate(e[0])
	}
	terms := make([]streamPredicate, 0, len(e))
	for _, x := range e {
		p := simplePredicate(x)
		if p == nil {
			return nil
		}
		terms = append(terms, *p)
	}
	return &streamPredicate{terms: terms, and: and}
}

func simpleQuery(q *query, p *streamPredicate) *streamPredicate {
	if !q.relative || len(q.segments) == 0 {
		return nil
	}
	first, ok := staticStep(q.segments[0])
	if !ok || first.index != locNameIndex {
		return nil
	}
	p.name, p.tail = first.text, q.segments[1:]
	return p
}

func (p *streamPredicate) matches(v *Value) bool {
	if p.exists {
		return v != nil
	}
	if p.reverse {
		return compare(p.op, p.literal, v)
	}
	return compare(p.op, v, p.literal)
}

// Share negation and short-circuit semantics across decoded and raw tests.
func (p *streamPredicate) test(leaf func(*streamPredicate) bool) bool {
	if p.terms == nil {
		return leaf(p) != p.negate
	}
	for i := range p.terms {
		// A false AND term or a true OR term decides the group.
		if match := p.terms[i].test(leaf); match != p.and {
			return match != p.negate
		}
	}
	return p.and != p.negate
}

// Visit array elements in order and object members in document order. Save
// the member name before reading its value invalidates the decoder token.
func (s *streamer) filter(i int, p *segmentPlan, loc *location) bool {
	// Root-dependent filters historically return compact Raw encodings from
	// the walker, not the original candidate text.
	final := s.final(i+1) && s.rest.root == nil
	_, ok := s.eachChild(func(tok jsontext.Token, j int64) bool {
		if final {
			return s.filterRaw(p)
		}
		if loc != nil && j < 0 {
			s.name = append(s.name[:0], tok.String()...)
		}
		v, next, err := s.filterNext(i, p)
		if err != nil {
			return s.fail(err)
		}
		if v == nil {
			return true
		}
		var cl *location
		if j >= 0 {
			cl = loc.elem(&s.locs, int(j))
		} else if loc != nil {
			cl = loc.child(&s.locs, string(s.name))
		}
		return s.emitKept(i, v, cl, next)
	})
	return ok
}

// filterNext returns the passing candidate, or the result of its fused tail.
func (s *streamer) filterNext(i int, p *segmentPlan) (*Value, int, error) {
	fp := p.fp
	object := s.dec.PeekKind() == jsontext.KindBeginObject
	if object && p.simple != nil && fp.result != 0 && s.keptTail.activeAt(i+1) {
		v, err := s.filteredTailRaw(p)
		return v, s.prefix, err
	}
	if p.tempPred {
		s.vd.beginScope()
	}
	var v *Value
	var err error
	switch {
	case object && fp.valid && !fp.isTest:
		v, err = s.vd.decodeProjection(s.dec, fp, s.buffered)
	case p.tempPred:
		v, err = s.vd.value(s.dec)
	default:
		v, err = s.decode()
	}
	pass := false
	if err == nil {
		if p.simple != nil {
			pass = p.simple.test(func(leaf *streamPredicate) bool { return leaf.matches(evalSegments(v.Get(leaf.name), leaf.tail)) })
		} else {
			pass = p.filter.expr.test(s.rest.root, v)
		}
	}
	if p.tempPred {
		s.vd.endScope(pass)
	}
	if !pass {
		return nil, 0, err
	}
	return v, i + 1, nil
}

func (s *streamer) filterScan(fp *filterPlan) filterScan {
	if cap(s.rawSpans) < fp.leaves {
		s.rawSpans = make([]valueSpan, fp.leaves)
	}
	return filterScan{plan: fp, d: &s.vd, spans: s.rawSpans[:fp.leaves]}
}

// Member text expires on the next read. Preserve only the result span, not
// its whole parent, and don't materialize even a composite result on a miss.
func (s *streamer) filteredTailRaw(p *segmentPlan) (*Value, error) {
	fp := p.fp
	var small [4]rawState
	var states []rawState
	if fp.leaves <= len(small) {
		states = small[:fp.leaves]
	} else {
		if cap(s.rawStates) < fp.leaves {
			s.rawStates = make([]rawState, fp.leaves)
		}
		states = s.rawStates[:fp.leaves]
		clear(states)
	}
	scan := filterScan{plan: fp, d: &s.vd, states: states}
	s.vd.projSeen = s.vd.projSeen[:0]
	s.rawResult = s.rawResult[:0]
	dec := s.dec
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	for dec.PeekKind() != jsontext.KindEndObject {
		q, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		child := fp.child(0, s.vd.unquote(q, true), locNameIndex)
		if child == 0 {
			if err := dec.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		if !validateRawValueRange(raw, 0, len(raw)) {
			return nil, ErrNumberOutOfRange
		}
		if !scan.first(0, child) {
			continue
		}
		scan.member(raw, child, 0, len(raw))
		if scan.tooLong {
			return nil, errValueTooLong
		}
		if sp := scan.result; sp.end != 0 {
			s.rawResult = append(s.rawResult, raw[sp.start:sp.end]...)
			scan.result = valueSpan{}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	if len(s.rawResult) == 0 || !p.simple.test(func(leaf *streamPredicate) bool {
		state := states[leaf.slot]
		if !state.present {
			return leaf.matches(nil)
		}
		return state.match
	}) {
		return nil, nil
	}
	return s.vd.filterResult(s.rawResult)
}

// A final Raw result yields the original text. Only members observed by the
// predicate are decoded or range checked.
func (s *streamer) filterRaw(p *segmentPlan) bool {
	raw, err := s.readRaw()
	if err != nil {
		return s.fail(err)
	}
	if p.simple != nil && p.fp.hasRaw && raw[0] == '{' {
		scan := s.filterScan(p.fp)
		pass, err := scan.testObject(raw, p.simple, false)
		if err != nil {
			return s.fail(err)
		}
		return !pass || s.yieldText(raw)
	}
	if p.tempPred {
		s.vd.beginScratch()
	}
	var v *Value
	if p.fp.valid && raw[0] == '{' {
		v, err = s.vd.rawProjectedObject(raw, p.fp)
	} else {
		v, _, err = s.vd.rawValue(raw, 0)
	}
	pass := err == nil && p.filter.expr.test(s.rest.root, v)
	if p.tempPred {
		s.vd.endScope(false)
	}
	if err != nil {
		return s.fail(err)
	}
	return !pass || s.yieldText(raw)
}

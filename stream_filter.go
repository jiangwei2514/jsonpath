package jsonpath

import "encoding/json/jsontext"

// streamPredicate tests one named member without constructing its parent object.
// Function calls and expressions that observe the whole candidate stay generic.
// A conjunction or disjunction of such tests (as in ?@.a == 1 && @.b == 2) is
// itself a predicate: its terms are tested in order with the short-circuit
// semantics of andExpr and orExpr, and the candidate fields they observe are
// collected in observed (see simplePredicate).
type streamPredicate struct {
	name    string
	tail    []*segment
	literal *Value
	op      cmpOp
	exists  bool
	reverse bool
	negate  bool
	// terms is set for a conjunction (and) or disjunction (or) instead of the
	// leaf fields above; exactly one of name and terms is set.
	terms []streamPredicate
	and   bool
	// observed holds every member name the predicate observes, including the
	// names of its terms. simplePredicate fills it once at parse time, so that
	// plans, which are shared by concurrent evaluations, never write it later.
	observed observedNames
}

// observedNames is the set of the candidate members a simple predicate tests,
// with the common case of a single name kept apart: comparing that name beats a
// map lookup in the per-member loop of filterFields, as a short key set is
// scanned rather than indexed (see [keySet]). The zero value observes no name.
type observedNames struct {
	set  map[string]struct{} // every observed name, also when solo
	one  string              // the only observed name, when solo
	solo bool                // the predicate observes a single name
}

// has reports whether b is an observed name.
func (n observedNames) has(b []byte) bool {
	if n.solo {
		return string(b) == n.one
	}
	_, ok := n.set[string(b)]
	return ok
}

func simplePredicate(e logicalExpr) *streamPredicate {
	p := simplePredicateOf(e)
	if p == nil {
		return nil
	}
	// The observed names are collected once, at parse time: plans are shared by
	// concurrent evaluations, so nothing may be cached lazily on the predicate
	// later.
	names := make(map[string]struct{}, 2)
	p.collectNames(names)
	p.observed.set = names
	if len(names) == 1 {
		for name := range names {
			p.observed.one, p.observed.solo = name, true
		}
	}
	return p
}

func simplePredicateOf(e logicalExpr) *streamPredicate {
	switch e := e.(type) {
	case notExpr:
		if p := simplePredicateOf(e.x); p != nil {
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

// simpleTerms returns the predicate of a conjunction or disjunction whose every
// term is a simple predicate, or nil. A single term is the term itself.
func simpleTerms(e []logicalExpr, and bool) *streamPredicate {
	if len(e) == 1 {
		return simplePredicateOf(e[0])
	}
	terms := make([]streamPredicate, 0, len(e))
	for _, x := range e {
		p := simplePredicateOf(x)
		if p == nil {
			return nil
		}
		terms = append(terms, *p)
	}
	return &streamPredicate{terms: terms, and: and}
}

// simpleQuery gives p the name and tail of q, which must be relative and start
// with a single name selector, or reports nil.
func simpleQuery(q *query, p *streamPredicate) *streamPredicate {
	if !q.relative || len(q.segments) == 0 {
		return nil
	}
	first := q.segments[0]
	if first.descendant || len(first.selectors) != 1 {
		return nil
	}
	name, ok := first.selectors[0].(*nameSelector)
	if !ok {
		return nil
	}
	p.name, p.tail = name.name, q.segments[1:]
	return p
}

// test evaluates the predicate on a decoded candidate object.
func (p *streamPredicate) test(v *Value) bool {
	return p.testMembers(v.Members())
}

// testMembers evaluates the predicate on the observed members directly,
// without building their parent object (see filterFields).
func (p *streamPredicate) testMembers(ms []Member) bool {
	if p.terms != nil {
		var ok bool
		if p.and {
			ok = true
			for i := range p.terms {
				if !p.terms[i].testMembers(ms) {
					ok = false
					break
				}
			}
		} else {
			for i := range p.terms {
				if p.terms[i].testMembers(ms) {
					ok = true
					break
				}
			}
		}
		return ok != p.negate
	}
	// The members hold the observed fields; select the one this leaf tests,
	// then apply its tail. A missing member (nil) is Nothing, so comparisons
	// such as @.missing != 'x' keep the semantics they have on a fully
	// decoded candidate.
	v := evalSegments(firstMember(ms, p.name), p.tail)
	var ok bool
	if p.exists {
		ok = v != nil
	} else {
		l, r := v, p.literal
		if p.reverse {
			l, r = r, l
		}
		ok = compare(p.op, l, r)
	}
	return ok != p.negate
}

// collectNames adds to names every member name the predicate observes. Every
// observed member must be decoded even when short-circuit evaluation never tests
// it, since decoding also reports its errors (an out-of-range number, a
// duplicate name); that is why the names of all terms are collected, including
// those of a branch a given candidate skips.
func (p *streamPredicate) collectNames(names map[string]struct{}) {
	if p.terms != nil {
		for i := range p.terms {
			p.terms[i].collectNames(names)
		}
		return
	}
	names[p.name] = struct{}{}
}

// filter applies the filter selector of segment i to the object or array being
// streamed. Members of an object are visited in document order, which is one of
// the orders RFC 9535 Section 2.3.5.2 allows, since the order of the children of
// an object is not stipulated; the elements of an array are visited in array
// order, as that section requires.
//
// The name of a member is copied to s.name, which decoding the candidate
// overwrites, and only made a string for the members that pass the filter.
func (s *streamer) filter(i int, p *segmentPlan, loc *location) bool {
	final := s.final(i + 1)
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

// filterNext reads the next filter candidate and tests it. It returns the value
// to emit, and the segment index to resume at: i+1 for the candidate itself,
// or s.prefix when it is the descendant selected by the kept tail. A nil value
// with no error means that the filter rejects the candidate.
func (s *streamer) filterNext(i int, p *segmentPlan) (v *Value, next int, err error) {
	if s.simpleTail(i, p) && s.dec.PeekKind() == jsontext.KindBeginObject {
		v, err = s.filteredTail(i, p)
		return v, s.prefix, err
	}
	if p.tempPred {
		// Decode the candidate into the checkpointable result arena. A miss
		// rolls the arena back for the next candidate; a hit keeps its slots
		// as the result itself, without a copy.
		s.vd.beginScope()
		v, err = s.candidate(p)
		if err != nil {
			s.vd.endScope(false)
			return nil, 0, err
		}
		var pass bool
		if p.simple != nil {
			// The projected candidate holds every member the predicate observes
			// (see projectableNames): test it directly instead of walking the
			// expression tree of the generic evaluator.
			pass = p.simple.test(v)
		} else {
			pass = p.filter.expr.test(s.rest.root, v)
		}
		if !pass {
			s.vd.endScope(false)
			return nil, 0, nil
		}
		s.vd.endScope(true)
		return v, i + 1, nil
	}
	v, err = s.candidate(p)
	if err != nil {
		return nil, 0, err
	}
	var pass bool
	if p.simple != nil {
		pass = p.simple.test(v)
	} else {
		pass = p.filter.expr.test(s.rest.root, v)
	}
	if !pass {
		return nil, 0, nil
	}
	return v, i + 1, nil
}

func (s *streamer) simpleTail(i int, p *segmentPlan) bool {
	j := i + 1
	return p.simple != nil && p.proj != nil && j < s.prefix &&
		s.keptTail.activeAt(j) && s.plans[j].names.keys != nil
}

func (s *streamer) filteredTail(i int, p *segmentPlan) (*Value, error) {
	outName := s.plans[i+1].names.keys[0]
	if p.tempPred {
		s.vd.beginScope()
		tested, out, err := s.vd.filterFields(s.dec, p.simple.observed, outName, s.buffered, s.tested)
		if err != nil {
			s.vd.endScope(false)
			return nil, err
		}
		s.tested = tested
		if !p.simple.testMembers(tested) {
			s.vd.endScope(false)
			return nil, nil
		}
		// The out member is decoded even when the predicate never reads it, so
		// a missing one must reject the candidate exactly as evaluating the
		// tail segment on a fully decoded candidate would.
		if out == nil {
			s.vd.endScope(false)
			return nil, nil
		}
		// The candidate passed and its storage is kept: follow the remaining
		// singular tail on the decoded value without copying it out.
		s.vd.endScope(true)
		return evalSegments(out, s.segs[i+2:s.prefix]), nil
	}
	tested, out, err := s.vd.filterFields(s.dec, p.simple.observed, outName, s.buffered, s.tested)
	if err != nil {
		return nil, err
	}
	s.tested = tested
	if !p.simple.testMembers(tested) {
		return nil, nil
	}
	if out == nil {
		return nil, nil
	}
	return evalSegments(out, s.segs[i+2:s.prefix]), nil
}

// filterFields decodes the observable fields but not their parent object.
// Repeated observable fields are still decoded for errors; only the first one
// counts, as in a fully decoded candidate. The observed members are appended to
// ms, the caller's reusable scratch slice (cleared on entry), and returned in
// document order, so that the predicate evaluates them as on a fully decoded
// candidate (see streamPredicate.testMembers). Under a scoped decode the values
// come from the checkpointable result arena, so a stream of candidates allocates
// nothing per one. No object is built.
func (d *valueDecoder) filterFields(dec *jsontext.Decoder, tests observedNames, outName string, buffered bool, ms []Member) ([]Member, *Value, error) {
	if buffered {
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, nil, err
		}
		return d.rawFilterFields(raw, tests, outName, ms)
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, nil, err
	}
	ms = ms[:0]
	var out *Value
	for dec.PeekKind() != jsontext.KindEndObject {
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, nil, err
		}
		name := d.unquote(raw, true)
		test := tests.has(name)
		keep := string(name) == outName
		if !test && !keep {
			if err := dec.SkipValue(); err != nil {
				return nil, nil, err
			}
			continue
		}
		// The name to record is taken before the value is decoded: decoding may
		// unquote a string into d.unquoted, which name would alias when the
		// reader delivers tokens in small pieces (see unquote).
		var key string
		if test {
			key = d.filterName(name, tests)
		}
		v, err := d.value(dec)
		if err != nil {
			return nil, nil, err
		}
		if test {
			ms = append(ms, Member{Name: key, Value: v})
		}
		if keep && out == nil {
			out = v
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, nil, err
	}
	return ms, out, nil
}

func (d *valueDecoder) rawFilterFields(raw []byte, tests observedNames, outName string, ms []Member) ([]Member, *Value, error) {
	ms = ms[:0]
	var out *Value
	for i := rawSpace(raw, 1); raw[i] != '}'; i = rawNext(raw, i) {
		end, esc := rawStringEnd(raw, i)
		name := d.unquote(raw[i:end], esc)
		i = rawSpace(raw, rawSpace(raw, end)+1)
		test := tests.has(name)
		keep := string(name) == outName
		if !test && !keep {
			i = rawValueEnd(raw, i)
			continue
		}
		// As in filterFields, the name to record is taken before the value is
		// decoded, since rawValue may unquote into d.unquoted.
		var key string
		if test {
			key = d.filterName(name, tests)
		}
		v, end, err := d.rawValue(raw, i)
		if err != nil {
			return nil, nil, err
		}
		if test {
			ms = append(ms, Member{Name: key, Value: v})
		}
		if keep && out == nil {
			out = v
		}
		i = end
	}
	return ms, out, nil
}

// filterName returns the name to record for the observed member that name
// denotes. A predicate that observes one name owns it as a string already, so
// it is reused instead of interning a copy of the name (see nameOf).
func (d *valueDecoder) filterName(name []byte, tests observedNames) string {
	if tests.solo {
		return tests.one
	}
	return d.nameOf(name)
}

// filterRaw applies the filter of p to the next candidate, a result that is
// yielded as text if it passes (see final).
//
// The candidate is read as text, which the decoder validates with a byte
// scan, and the value the filter tests is then taken out of that text by
// valueDecoder.rawValue, which needs no validation and skips the members the
// filter does not observe (see segmentPlan.testProj) by bytes. Decoding the
// text again with a jsontext.Decoder instead would cost about as much as
// decoding the candidate in the first place.
func (s *streamer) filterRaw(p *segmentPlan) bool {
	raw, err := s.readRaw()
	if err != nil {
		return s.fail(err)
	}
	if p.simple != nil && raw[0] == '{' {
		// The candidate itself is the result, so no member of it is kept: the
		// out name only repeats the tested name of a single-name predicate, and
		// a conjunction leaves it empty.
		if p.tempPred {
			s.vd.beginScratch()
			ms, _, err := s.vd.rawFilterFields(raw, p.simple.observed, p.simple.name, s.tested)
			if err != nil {
				s.vd.endScope(false)
				return s.fail(err)
			}
			s.tested = ms
			pass := p.simple.testMembers(ms)
			// The result is the raw text, so the decoded candidate is scratch
			// and is always rolled back.
			s.vd.endScope(false)
			return !pass || s.yieldText(raw)
		}
		ms, _, err := s.vd.rawFilterFields(raw, p.simple.observed, p.simple.name, s.tested)
		if err != nil {
			return s.fail(err)
		}
		s.tested = ms
		return !p.simple.testMembers(ms) || s.yieldText(raw)
	}
	var v *Value
	if p.tempPred {
		s.vd.beginScratch()
		if p.testProj != nil && raw[0] == '{' {
			v, _, err = s.vd.rawObject(raw, 0, p.testProj)
		} else {
			v, _, err = s.vd.rawValue(raw, 0)
		}
		if err != nil {
			s.vd.endScope(false)
			return s.fail(err)
		}
		pass := p.filter.expr.test(s.rest.root, v)
		s.vd.endScope(false)
		return !pass || s.yieldText(raw)
	}
	if p.testProj != nil && raw[0] == '{' {
		v, _, err = s.vd.rawObject(raw, 0, p.testProj)
	} else {
		v, _, err = s.vd.rawValue(raw, 0)
	}
	if err != nil {
		return s.fail(err)
	}
	if !p.filter.expr.test(s.rest.root, v) {
		return true
	}
	return s.yieldText(raw)
}

// candidate reads the next filter candidate. Candidates are objects in
// practice, and only the members the query can still observe need to be
// decoded; see projectableNames.
func (s *streamer) candidate(p *segmentPlan) (*Value, error) {
	if p.proj != nil && s.dec.PeekKind() == jsontext.KindBeginObject {
		return s.vd.decodeObject(s.dec, p.proj, s.buffered)
	}
	if s.vd.scoped {
		// Keep the scoped candidate in the checkpointable arena; decode's
		// standaloneText and slab reset path would bypass it.
		return s.vd.value(s.dec)
	}
	return s.decode()
}

// projectableNames returns the members of a filter candidate at segment i that
// the query can still observe, or nil if the candidate must be decoded in full.
//
// Projecting is sound only when every member such a candidate exposes is
// selected by name: the filter and the segments after it may then read the
// members they name, and cannot reach the ones that are dropped. Descendant,
// wildcard, slice and filter selectors would reach arbitrary members, and a
// bare "@" observes the candidate as a whole, so all of those fall back to a
// full decode.
//
// When the filter is the last segment the candidate itself is a result, so
// nothing may be dropped either.
func projectableNames(f *filterSelector, segs []*segment, i int) map[string]struct{} {
	if i+1 >= len(segs) {
		return nil
	}
	names := filterNames(f)
	if names == nil {
		return nil
	}
	// Only the first segment after the filter selects members of the candidate;
	// the ones after it run on values that are already decoded in full.
	next := segs[i+1]
	if next.descendant {
		return nil
	}
	for _, sel := range next.selectors {
		switch sel := sel.(type) {
		case *nameSelector:
			names[sel.name] = struct{}{}
		case *indexSelector:
			// An index selects nothing from an object, and only object
			// candidates are ever projected.
		default:
			return nil
		}
	}
	return names
}

// filterNames returns the members of a candidate that f observes, or nil if
// it observes the candidate as a whole; see projectableNames.
func filterNames(f *filterSelector) map[string]struct{} {
	names := make(map[string]struct{}, 2)
	if !collectExprNames(f.expr, names) {
		return nil
	}
	return names
}

// collectExprNames adds to names the members of the current node that a filter
// expression can observe. It reports whether the expression observes nothing
// else.
func collectExprNames(e logicalExpr, names map[string]struct{}) bool {
	switch e := e.(type) {
	case orExpr:
		for _, x := range e {
			if !collectExprNames(x, names) {
				return false
			}
		}
		return true
	case andExpr:
		for _, x := range e {
			if !collectExprNames(x, names) {
				return false
			}
		}
		return true
	case notExpr:
		return collectExprNames(e.x, names)
	case existsExpr:
		return collectQueryNames(e.q, names)
	case compareExpr:
		return collectValueNames(e.left, names) && collectValueNames(e.right, names)
	case funcLogicalExpr:
		return collectCallNames(e.call, names)
	case funcExistsExpr:
		return collectCallNames(e.call, names)
	}
	return false
}

func collectValueNames(v valueExpr, names map[string]struct{}) bool {
	switch v := v.(type) {
	case literalExpr:
		return true
	case singularQueryExpr:
		return collectQueryNames(v.q, names)
	case funcValueExpr:
		return collectCallNames(v.call, names)
	}
	return false
}

func collectNodesNames(n nodesExpr, names map[string]struct{}) bool {
	switch n := n.(type) {
	case queryNodesExpr:
		return collectQueryNames(n.q, names)
	case funcNodesExpr:
		return collectCallNames(n.call, names)
	}
	return false
}

func collectCallNames(c *funcCall, names map[string]struct{}) bool {
	for _, a := range c.args {
		switch a.typ {
		case ValueType:
			if !collectValueNames(a.value, names) {
				return false
			}
		case LogicalType:
			if !collectExprNames(a.logical, names) {
				return false
			}
		case NodesType:
			if !collectNodesNames(a.nodes, names) {
				return false
			}
		}
	}
	return true
}

// collectQueryNames adds to names the members of the current node that q
// selects. Only the first segment selects from the current node: whatever it
// selects is decoded in full, so deeper segments need no analysis.
func collectQueryNames(q *query, names map[string]struct{}) bool {
	if !q.relative || len(q.segments) == 0 {
		// An absolute query is not streamable, and a bare "@" observes the
		// candidate itself.
		return false
	}
	first := q.segments[0]
	if first.descendant {
		return false
	}
	for _, sel := range first.selectors {
		switch sel := sel.(type) {
		case *nameSelector:
			names[sel.name] = struct{}{}
		case *indexSelector:
			// An index selects nothing from an object.
		default:
			return false
		}
	}
	return true
}

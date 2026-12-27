package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
)

// planRootFilter recognizes $.items[?...], where all absolute queries in
// the predicate and tail start at siblings of items. A reference into items
// itself would need the same token stream both as root input and as candidates.
func planRootFilter(segs []*segment, plans []segmentPlan, root *filterPlan) int32 {
	if len(plans) < 2 || segs[0].descendant || segs[1].descendant || len(segs[0].selectors) != 1 ||
		len(plans[0].names.keys) != 1 || plans[1].mode != selectFilter {
		return 0
	}
	name := plans[0].names.keys[0]
	var need int32
	nodes := root.nodes
	for i := nodes[0].first; i != 0; i = nodes[i].next {
		if nodes[i].name == name {
			return 0
		}
		need++
	}
	return need
}

// rootFilter reads the root object once. When all dependencies precede the
// target, candidates go directly through the ordinary token filter. Otherwise
// keep only the target's JSON text until the remaining fields (or their absence)
// are known. The decoder owns ReadValue's bytes only until the next read.
func (s *streamer) rootFilter(loc *location) bool {
	if s.dec.PeekKind() != jsontext.KindBeginObject {
		return s.skip()
	}
	name := s.plans[0].names.keys[0]
	p := s.plans[0].root
	need := int(s.plans[0].rootInputs)
	fields := make([]Member, 0, need)
	var pending []byte
	matched := false
	apply := func() bool {
		s.rest.root = Object(fields...)
		cl := loc.child(&s.locs, name)
		if pending == nil {
			return s.filter(1, &s.plans[1], cl)
		}
		// Replay only the target. Restore the original decoder even on an
		// early stop so completion can drain the rest of the root object.
		dec := s.dec
		s.dec = jsontext.NewDecoder(bytes.NewBuffer(pending), dec.Options())
		ok := s.filter(1, &s.plans[1], cl)
		s.dec, pending = dec, nil
		return ok
	}
	_, ok := s.eachChild(func(tok jsontext.Token, _ int64) bool {
		key := tok.String()
		if key == name && !matched {
			matched = true
			switch s.dec.PeekKind() {
			case jsontext.KindBeginArray, jsontext.KindBeginObject:
			default:
				return s.skip()
			}
			if len(fields) == need {
				return apply()
			}
			raw, err := s.dec.ReadValue()
			if err != nil {
				return s.fail(err)
			}
			pending = bytes.Clone(raw)
			return true
		}
		child := p.child(0, []byte(key), locNameIndex)
		if child == 0 {
			return s.skip()
		}
		// With AllowDuplicateNames, name selection uses the first member.
		for _, m := range fields {
			if m.Name == key {
				return s.skip()
			}
		}
		var v *Value
		var err error
		switch {
		case p.nodes[child].full:
			v, err = s.vd.value(s.dec)
		case s.dec.PeekKind() == jsontext.KindBeginObject:
			v, err = s.vd.projectedMembers(s.dec, p, child)
		default:
			// Only named children are observable, and none exist here.
			v, err = emptyObject, s.dec.SkipValue()
		}
		if err != nil {
			return s.fail(err)
		}
		fields = append(fields, Member{Name: p.nodes[child].name, Value: v})
		if pending != nil && len(fields) == need {
			return apply()
		}
		return true
	})
	if !ok || pending == nil {
		return ok
	}
	// Missing dependencies become known only at the closing delimiter.
	return apply()
}

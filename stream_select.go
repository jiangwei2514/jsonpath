package jsonpath

import "encoding/json/jsontext"

// match returns the first selector, from b.next on, that has not matched yet
// and selects key, and the number of such selectors.
func (k *keySet[K]) match(b *streamBuf, key K) (first, n int) {
	first = -1
	if idx := k.index; idx != nil {
		for i := idx.heads[key]; i != 0; i = idx.links[i-1] {
			if at := i - 1; at >= b.next && !b.sels[at].done {
				if first < 0 {
					first = at
				}
				n++
			}
		}
		return first, n
	}
	for i := b.next; i < len(k.keys); i++ {
		if !b.sels[i].done && k.keys[i] == key {
			if first < 0 {
				first = i
			}
			n++
		}
	}
	return first, n
}

// keep records st, the matched state of a child, as the state of every selector
// from first on that has not matched yet and selects key. The value is shared
// when several selectors select the same child.
func (k *keySet[K]) keep(b *streamBuf, key K, first int, st selState) {
	if idx := k.index; idx != nil {
		for i := idx.heads[key]; i != 0; i = idx.links[i-1] {
			if at := i - 1; !b.sels[at].done {
				b.sels[at] = st
			}
		}
		return
	}
	for i := first; i < len(k.keys); i++ {
		if !b.sels[i].done && k.keys[i] == key {
			b.sels[i] = st
		}
	}
}

// visit processes a child matched by n selectors, starting at first, as input
// of segment i. n must be positive. The child is streamed when its turn has
// come in selector order, and kept otherwise. It is read once even when
// several selectors select it.
func (k *keySet[K]) visit(s *streamer, i int, b *streamBuf, first, n int, loc *location) bool {
	if n == 1 && first == b.next {
		if !s.value(i+1, loc) {
			return false
		}
		b.resolve(first)
	} else {
		st, err := s.keepNext(i+1, loc)
		if err != nil {
			return s.fail(err)
		}
		k.keep(b, k.keys[first], first, st)
	}
	return s.emitPending(i, b)
}

// keyed applies the name and index selectors of segment i to the object or
// array being streamed. The first member or element with a given key is
// selected, like Value.Get.
//
// The results are those of the selectors in selector order, not in document
// order (RFC 9535 Section 2.5.1.2): a child that a later selector matches
// before an earlier one is kept in b until the selectors before it are
// resolved, see emitPending.
//
// A negative index needs the length of the array, so the last elements are
// kept as raw text in a window until it ends, and only the selected ones are
// decoded.
func (s *streamer) keyed(i int, p *segmentPlan, loc *location, obj bool) bool {
	if obj && len(p.names.keys) == 1 {
		return s.objectName(i, p.names.keys[0], loc)
	}
	if !obj && len(p.indexes.keys) == 1 && p.hold == 0 {
		idx := p.indexes.keys[0]
		_, ok := s.eachChild(func(tok jsontext.Token, j int64) bool {
			if j != idx {
				return s.skip()
			}
			return s.value(i+1, loc.elem(&s.locs, int(j)))
		})
		return ok
	}
	b := s.buf(i)
	if obj {
		b.reset(len(p.names.keys), 0)
	} else {
		b.reset(len(p.indexes.keys), p.hold)
	}
	var length int64
	var ok bool
	if !obj && len(p.indexes.keys) == 1 && p.hold > 0 {
		// A single negative index only needs the trailing raw window.
		length, ok = s.readWindow(b)
	} else {
		length, ok = s.eachChild(func(tok jsontext.Token, j int64) bool {
			if j >= 0 {
				return s.indexKey(i, p, b, j, loc)
			}
			return s.nameKey(i, p, b, tok, loc)
		})
	}
	if !ok {
		return false
	}
	if !obj && p.hold > 0 {
		// Resolve the negative indexes against the length of the array.
		for k := b.next; k < len(p.indexes.keys); k++ {
			if idx := p.indexes.keys[k]; !b.sels[k].done && idx < 0 {
				if at := length + idx; at >= 0 {
					// No slot is reused before these are emitted below.
					st, err := s.windowed(i+1, b.rawAt(at), loc.elem(&s.locs, int(at)))
					if err != nil {
						return s.fail(err)
					}
					p.indexes.keep(b, idx, k, st)
				}
			}
		}
	}
	b.resolveRest()
	return s.emitPending(i, b)
}

// nameKey handles the next member of an object, whose name token is tok, as
// input of segment i.
func (s *streamer) nameKey(i int, p *segmentPlan, b *streamBuf, tok jsontext.Token, loc *location) bool {
	if b.next == len(p.names.keys) {
		// Every selector is resolved: nothing left in the object can be
		// observed.
		return s.skip()
	}
	// Matching must precede reading the member, which invalidates tok. The
	// matched selector owns the stable name used for buffered values and paths.
	first, n := p.names.match(b, tok.String())
	if n == 0 {
		return s.skip()
	}
	name := p.names.keys[first]
	return p.names.visit(s, i, b, first, n, loc.child(&s.locs, name))
}

// indexKey handles the next element of an array, at index j, as input of
// segment i.
func (s *streamer) indexKey(i int, p *segmentPlan, b *streamBuf, j int64, loc *location) bool {
	first, n := p.indexes.match(b, j)
	if p.hold > 0 {
		// The element may be one of the last ones that a negative index
		// reaches, so its text is kept whether or not a selector matched.
		raw, err := s.rawPush(b, j)
		if err != nil {
			return s.fail(err)
		}
		if n > 0 {
			st, err := s.windowed(i+1, raw, loc.elem(&s.locs, int(j)))
			if err != nil {
				return s.fail(err)
			}
			if st.raw != nil {
				// The slot may be reused before the turn of the element.
				st.raw = s.keepRaw(st.raw)
			}
			p.indexes.keep(b, j, first, st)
		}
		return s.emitPending(i, b)
	}
	if n == 0 {
		return s.skip()
	}
	return p.indexes.visit(s, i, b, first, n, loc.elem(&s.locs, int(j)))
}

// objectName applies a single name selector, which is by far the common case.
func (s *streamer) objectName(i int, name string, loc *location) bool {
	if !s.delim() {
		return false
	}
	matched := false
	for s.dec.PeekKind() != jsontext.KindEndObject {
		tok, err := s.dec.ReadToken()
		if err != nil {
			return s.fail(err)
		}
		var ok bool
		if !matched && tok.String() == name {
			matched = true
			ok = s.value(i+1, loc.child(&s.locs, name))
		} else {
			ok = s.skip()
		}
		if !ok {
			return false
		}
	}
	return s.delim()
}

// arraySlice applies the slice selector of segment i to an array.
//
// Elements with a non-negative bound are selected as they are streamed. A
// negative bound needs the length of the array: a negative start keeps the text
// of the trailing elements, and a negative end keeps a window of the elements
// on the step until enough elements have followed each of them to select it.
func (s *streamer) arraySlice(i int, p *segmentPlan, loc *location) bool {
	if p.hold == 0 {
		_, ok := s.eachChild(func(tok jsontext.Token, j int64) bool {
			if !inSlice(p.slice, j) {
				return s.skip()
			}
			return s.value(i+1, loc.elem(&s.locs, int(j)))
		})
		return ok
	}
	b := s.buf(i)
	b.reset(0, p.hold)
	if p.resolveAtEnd {
		// A negative start: the selected elements are among the last ones,
		// and which of them depends on the length of the array. Their text is
		// kept, and only the selected ones are decoded once the array ends.
		length, ok := s.readWindow(b)
		if !ok {
			return false
		}
		lower, upper := p.slice.bounds(length)
		final := s.final(i + 1)
		for k := lower; k < upper; k += p.slice.step {
			if final {
				if !s.yieldText(b.rawAt(k)) {
					return false
				}
				continue
			}
			st, err := s.windowed(i+1, b.rawAt(k), loc.elem(&s.locs, int(k)))
			if err != nil {
				return s.fail(err)
			}
			if st.v != nil && !s.emit(st.v, st.loc, s.keptIndex(i+1)) {
				return false
			}
		}
		return true
	}
	// A negative end: an element on the step is selected once enough elements
	// follow it, so it is emitted when it leaves the window, before its slot
	// is reused. The window is kept raw when the elements are results yielded
	// as text, and decoded otherwise, since most of them are results then;
	// elements off the step leave an empty slot.
	final, next := s.final(i+1), s.keptIndex(i+1)
	_, ok := s.eachChild(func(tok jsontext.Token, j int64) bool {
		if ej := j - p.hold; ej >= 0 && inSliceFrom(p.slice, ej) {
			if final {
				if !s.yieldText(b.rawAt(ej)) {
					return false
				}
			} else if v := b.ringAt(ej); v != nil && !s.emitKept(i, v, loc.elem(&s.locs, int(ej)), next) {
				return false
			}
		}
		if !inSliceFrom(p.slice, j) {
			if !s.skip() {
				return false
			}
			if final {
				b.rawPush(j, nil, false)
			} else {
				b.ringPush(j, nil)
			}
			return true
		}
		if final {
			if _, err := s.rawPush(b, j); err != nil {
				return s.fail(err)
			}
			return true
		}
		v, err := s.sliceElem(i, next)
		if err != nil {
			return s.fail(err)
		}
		b.ringPush(j, v)
		return true
	})
	// The elements still in the window are the last ones of the array and
	// are excluded by the negative end.
	return ok
}

// sliceElem decodes the next array element of a slice window: the element
// itself, or only the descendant that the kept tail selects when next is not
// i+1.
func (s *streamer) sliceElem(i, next int) (*Value, error) {
	if next == i+1 {
		return s.vd.decodeShared(s.dec)
	}
	raw, err := s.readRaw()
	if err != nil {
		return nil, err
	}
	v, _, err := s.tailValue(raw, s.plans[i+1:s.prefix], nil)
	return v, err
}

// inSlice reports whether index j is selected by a slice with a positive
// step and non-negative bounds.
func inSlice(s *sliceSelector, j int64) bool {
	return inSliceFrom(s, j) && !(s.hasEnd && j >= s.end)
}

// inSliceFrom reports whether index j is selected by a slice with a positive
// step whose end is negative, i.e. one that selects every j that has enough
// elements after it.
func inSliceFrom(s *sliceSelector, j int64) bool {
	var start int64
	if s.hasStart {
		start = s.start
	}
	return j >= start && (j-start)%s.step == 0
}

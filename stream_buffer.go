package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
)

// streamBuf holds what a streamed segment must keep while it cannot emit it
// yet: the values of selectors whose turn has not come in selector order, and
// the trailing elements of an array that a negative index or bound reaches.
//
// The trailing elements are kept either decoded, in ring, when most of them
// are results (a negative slice end), or as raw JSON text, in raw, when only
// a few of them will be selected once the length of the array is known (a
// negative index or slice start). Raw text aliases a buffered input, or is
// copied out of a streaming decoder, and is decoded only for the elements that
// are finally selected.
type streamBuf struct {
	sels []selState // per selector of the segment
	next int        // first selector whose turn has not come
	ring []*Value   // trailing decoded elements, see ringPush
	raw  [][]byte   // trailing raw elements, see rawPush
	hold int64      // size of the trailing window, see streamPlan.hold
}

// selState is the state of a selector of a segment that streamBuf keeps in
// selector order.
type selState struct {
	done bool      // matched, or known to select nothing
	v    *Value    // the value it matched, until its turn comes
	loc  *location // the location of v
	// raw is the text of the value it matched instead of v when that value is
	// a result yielded as text, see streamer.final.
	raw []byte
}

// reset prepares b for a new container with n selectors and a window of hold
// trailing elements.
func (b *streamBuf) reset(n int, hold int64) {
	if cap(b.sels) < n {
		b.sels = make([]selState, n)
	} else {
		b.sels = b.sels[:n]
		clear(b.sels)
	}
	b.next = 0
	clear(b.ring)
	b.ring = b.ring[:0]
	// The raw buffers are kept, so that the slots of the next array reuse
	// them; they hold no reference to any Value.
	b.raw = b.raw[:0]
	b.hold = hold
}

// ringPush stores v, the array element at index j, in the trailing window.
//
// Elements are appended until the window holds hold of them and are then
// overwritten in place, so the window always holds the last min(j+1, hold)
// elements; an element that is still in the window can be read with ringAt.
func (b *streamBuf) ringPush(j int64, v *Value) {
	if int64(len(b.ring)) < b.hold {
		b.ring = append(b.ring, v)
		return
	}
	b.ring[j%b.hold] = v
}

// ringAt returns the value of the element at index j, which must still be in
// the decoded window.
func (b *streamBuf) ringAt(j int64) *Value {
	return b.ring[j%int64(len(b.ring))]
}

// rawPush is like ringPush for the raw window: it stores raw, the text of the
// element at index j, into its slot and returns it. When alias is set, raw
// aliases the input of a buffered decoder, which outlives the stream, so it is
// stored as is; otherwise it is copied, and the slot's buffer is reused, so the
// window allocates only while its elements grow. An index that is still in the
// window can be read with rawAt.
func (b *streamBuf) rawPush(j int64, raw []byte, alias bool) []byte {
	var slot *[]byte
	if n := len(b.raw); int64(n) < b.hold {
		if n < cap(b.raw) {
			b.raw = b.raw[:n+1]
		} else {
			b.raw = append(b.raw, nil)
		}
		slot = &b.raw[n]
	} else {
		slot = &b.raw[j%b.hold]
	}
	if alias {
		*slot = raw
	} else {
		*slot = append((*slot)[:0], raw...)
	}
	return *slot
}

// rawAt returns the text of the element at index j, which must still be in
// the raw window.
func (b *streamBuf) rawAt(j int64) []byte {
	return b.raw[j%int64(len(b.raw))]
}

// resolve marks the selector at index k as matched by the value that was
// just streamed through the rest of the query, which was its turn.
func (b *streamBuf) resolve(k int) {
	b.sels[k].done = true
	b.next++
}

// resolveRest marks the selectors that have not matched by the end of the
// container as selecting nothing.
func (b *streamBuf) resolveRest() {
	for k := b.next; k < len(b.sels); k++ {
		b.sels[k].done = true
	}
}

// buf returns the scratch buffers of segment i, allocating them on first use.
func (s *streamer) buf(i int) *streamBuf {
	if s.bufs == nil {
		s.bufs = make([]streamBuf, s.prefix)
	}
	return &s.bufs[i]
}

// emitPending emits the values kept for segment i whose turn has come in
// selector order (RFC 9535 Section 2.5.1.2); the ones that a later selector
// matched stay in memory.
func (s *streamer) emitPending(i int, b *streamBuf) bool {
	next := s.keptIndex(i + 1)
	for b.next < len(b.sels) && b.sels[b.next].done {
		st := &b.sels[b.next]
		if v := st.v; v != nil {
			st.v = nil
			if !s.emit(v, st.loc, next) {
				return false
			}
		} else if raw := st.raw; raw != nil {
			st.raw = nil
			if !s.yieldText(raw) {
				return false
			}
		}
		b.next++
	}
	return true
}

// keptIndex returns the resume segment index: the segment after any tail
// evaluated while preparing a kept value, not the tail's length. i is the next
// segment for the original, unprojected value.
//
// Returning s.prefix requires preparation to apply [i, s.prefix), keep only
// its selected descendant, and advance the location through that same tail.
// Emission must resume at s.prefix: a non-streamable suffix must still run;
// s.prefix == len(s.segs) means the descendant is already a query result.
//
// Returning i keeps the original value and location, with evaluation starting
// at i. This helper applies no selectors itself. Preparation and emission must
// use the same decision, or the tail is skipped or evaluated twice.
func (s *streamer) keptIndex(i int) int {
	if s.buffered && i < s.prefix && s.plans[i].direct {
		return s.prefix
	}
	return i
}

// keepRaw returns text read by readRaw, or kept in a raw window, in a form
// that stays valid while it is kept for its turn in selector order: text taken
// from s.input is valid as it is, and other text is copied.
func (s *streamer) keepRaw(raw []byte) []byte {
	if s.input != nil {
		return raw
	}
	return bytes.Clone(raw)
}

// keepNext reads the next value of the decoder, which a selector matched
// before its turn, located at loc, as input of segment i, and returns the state
// it is kept in until then: its text when it is a result yielded as text (see
// final), or else the decoded value.
func (s *streamer) keepNext(i int, loc *location) (selState, error) {
	final := s.final(i)
	if final || s.keptIndex(i) != i {
		raw, err := s.readRaw()
		if err != nil {
			return selState{}, err
		}
		if final {
			return selState{done: true, raw: s.keepRaw(raw)}, nil
		}
		return s.windowed(i, raw, loc)
	}
	v, err := s.decode()
	if err != nil {
		return selState{}, err
	}
	return selState{done: true, v: v, loc: loc}, nil
}

// windowed returns the state of a selector that matched raw, an element kept
// in a raw window, located at loc, as input of segment i: the text itself when
// it is a result yielded as text (see final), or else the decoded element. The
// text is valid until its slot is reused, see keepRaw.
func (s *streamer) windowed(i int, raw []byte, loc *location) (selState, error) {
	if s.final(i) {
		return selState{done: true, raw: raw}, nil
	}
	var v *Value
	var err error
	if s.keptIndex(i) != i {
		v, loc, err = s.tailValue(raw, s.plans[i:s.prefix], loc)
	} else {
		v, err = s.vd.decodeText(raw)
	}
	if err != nil {
		return selState{}, err
	}
	return selState{done: true, v: v, loc: loc}, nil
}

// rawPush reads the next value of the decoder as raw text and keeps it in the
// raw window of b as the element at index j. The returned text is valid until
// the slot is reused: it is copied into the slot, unless it is taken from
// s.input (see readRaw), which outlives the stream, and kept without copying.
func (s *streamer) rawPush(b *streamBuf, j int64) ([]byte, error) {
	raw, err := s.readRaw()
	if err != nil {
		return nil, err
	}
	return b.rawPush(j, raw, s.input != nil), nil
}

// readWindow consumes an array into b's trailing raw window, whose hold must
// be positive. It returns the length after consuming the closing delimiter.
func (s *streamer) readWindow(b *streamBuf) (count int64, ok bool) {
	if !s.delim() {
		return 0, false
	}
	for ; s.dec.PeekKind() != jsontext.KindEndArray; count++ {
		if _, err := s.rawPush(b, count); err != nil {
			return 0, s.fail(err)
		}
	}
	return count, s.delim()
}

// emitKept emits v, located at cl, resuming at next. When next is not i+1, v is
// the descendant selected by the singular tail of the streamed segments, so the
// location is advanced through that tail.
func (s *streamer) emitKept(i int, v *Value, cl *location, next int) bool {
	if next != i+1 {
		cl = s.tailLoc(s.plans[i+1:s.prefix], cl)
	}
	return s.emit(v, cl, next)
}

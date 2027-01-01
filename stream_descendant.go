package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
)

// The ordinary prefix still ends before '..': kept values, filter projections
// and the byte evaluator must not treat this as a singular child step.
type descendantPlan struct {
	kind        descKind
	name, field string
	// tail holds the static steps after a matched ..name (descNameTail) or
	// after the field of ..name[*].field (descWildcardField).
	tail []tailStep
}

type descKind uint8

const (
	descName          descKind = iota // ..name
	descNameTail                      // ..name followed by static steps
	descNameWildcard                  // ..name[*]
	descWildcardField                 // ..name[*].field followed by static steps
)

// tailStep is one step of a static descendant tail: a member name or a
// non-negative array index. staticStep admits only these, so following the
// tail never depends on the length of a container.
type tailStep struct {
	name  string
	index int // locNameIndex for a member name, otherwise an array index
}

// A directly streamed tail cannot select a member that is also a nested
// ..name match. A tail applied to a decoded field has no such restriction.
func staticTailSteps(segs []*segment, exclude *nameSelector) ([]tailStep, bool) {
	for _, seg := range segs {
		step, ok := staticStep(seg)
		if !ok || exclude != nil && step.index == locNameIndex && step.text == exclude.name {
			return nil, false
		}
	}
	steps := make([]tailStep, len(segs))
	for k, seg := range segs {
		step, _ := staticStep(seg)
		steps[k] = tailStep{name: step.text, index: step.index}
	}
	return steps, true
}

func planDescendant(segs []*segment) (descendantPlan, bool) {
	if len(segs[0].selectors) != 1 {
		return descendantPlan{}, false
	}
	name, ok := segs[0].selectors[0].(*nameSelector)
	if !ok {
		return descendantPlan{}, false
	}
	if len(segs) == 1 {
		return descendantPlan{kind: descName, name: name.name}, true
	}
	if !segs[1].descendant && len(segs[1].selectors) == 1 {
		if _, wildcard := segs[1].selectors[0].(wildcardSelector); wildcard {
			if len(segs) == 2 {
				return descendantPlan{kind: descNameWildcard, name: name.name}, true
			}
			field, static := staticStep(segs[2])
			// A result must not also start another projection. The tail after
			// the field is decoded with the field value, so it may contain any
			// static steps.
			if static && field.index == locNameIndex && field.text != name.name {
				if tail, ok := staticTailSteps(segs[3:], nil); ok {
					return descendantPlan{
						kind:  descWildcardField,
						name:  name.name,
						field: field.text,
						tail:  tail,
					}, true
				}
			}
			return descendantPlan{}, false
		}
	}
	if tail, ok := staticTailSteps(segs[1:], name); ok {
		return descendantPlan{kind: descNameTail, name: name.name, tail: tail}, true
	}
	return descendantPlan{}, false
}

// applyTail follows static steps in a decoded value, returning the selected
// value and its location, or nil if any step selects nothing.
func applyTail(v *Value, loc *location, arena *locArena, tail []tailStep) (*Value, *location) {
	for _, step := range tail {
		if v == nil {
			return nil, nil
		}
		if step.index == locNameIndex {
			v = v.Get(step.name)
			if v == nil {
				return nil, nil
			}
			loc = loc.child(arena, step.name)
			continue
		}
		j, ok := arrayIndex(v, int64(step.index))
		if !ok {
			return nil, nil
		}
		v = v.arr()[j]
		loc = loc.elem(arena, j)
	}
	return v, loc
}

// RFC 9535 2.5.2: apply the selector to a container before visiting
// any of its children. An object therefore blocks deeper results until its
// own match (including the projection) finishes or the object closes.
// Arrays never block. dest indexes the nearest blocking ancestor, or zero
// for immediate output. Splice pending queues in O(1) when a blocker clears.
type descendantFrame struct {
	loc              *location // cached only when a result needs this path
	name             []byte    // incoming object key in the active path buffer
	object, resolved bool
	projection       bool // this container supplies the children visited by [*]
	blockOwner       bool // resolving this frame also resolves its owner
	wildcardAll      bool // every child of this matched container is a result
	fieldSeen        bool // first .field wins when duplicate names are allowed
	matchSeen        bool // first ..name member of this container was processed
	// Only the frame testing the next static step holds tailOwner, the
	// index of the object whose ..name match started the tail.
	tail        []tailStep
	tailOwner   int
	index, dest int
	pending     pendingQueue
}

// Pending results are kept in linked batches, not linked one by one. Values
// and locations stay independently owned: a yielded Node does not retain its
// batch. Raw scalars share a byte batch (literal newlines cannot occur in a JSON
// scalar); neither a Raw batch nor a decoded one may cross a change of order.
type pendingBatch struct {
	nodes []Node
	raw   []byte
	next  *pendingBatch
}

type pendingQueue struct {
	single     Node // keep the first decoded result inline if it has no earlier batch
	head, tail *pendingBatch
}

func (q *pendingQueue) link(first, last *pendingBatch) {
	if q.head == nil {
		q.head = first
	} else {
		q.tail.next = first
	}
	q.tail = last
}

func (q *pendingQueue) append(other pendingQueue) {
	if other.single.Value != nil {
		q.add(other.single)
	}
	if other.head != nil {
		q.link(other.head, other.tail)
	}
}

func (q *pendingQueue) prepend(prefix pendingQueue) {
	prefix.append(*q)
	*q = prefix
}

func (q *pendingQueue) add(n Node) {
	if q.single.Value == nil && q.head == nil {
		// Many intermediate blockers forward just one match. Leave it
		// inline and add it to the receiving batch when the blocker clears.
		q.single = n
		return
	}
	b := q.tail
	if b == nil || len(b.nodes) == cap(b.nodes) {
		const firstSize, maxSize = 4, 128
		size := firstSize
		if b != nil && cap(b.nodes) != 0 {
			size = min(2*cap(b.nodes), maxSize)
		}
		b = &pendingBatch{nodes: make([]Node, 0, size)}
		q.link(b, b)
	}
	b.nodes = append(b.nodes, n)
}

func (q *pendingQueue) addRaw(raw []byte) {
	b := q.tail
	const batchSize = 4096
	if b == nil || b.raw == nil {
		b = &pendingBatch{}
		q.link(b, b)
	} else if len(b.raw)+1+len(raw) > batchSize {
		// Once a run fills a batch, avoid regrowing subsequent batches.
		b = &pendingBatch{raw: make([]byte, 0, max(batchSize, len(raw)))}
		q.link(b, b)
	} else {
		b.raw = append(b.raw, '\n')
	}
	b.raw = append(b.raw, raw...)
}

// descendantStack reserves index 0 as a sentinel: dest == 0 yields directly,
// tailOwner == 0 means no active tail. Other destinations are unresolved
// ancestors; resolved frames have no pending list. For ..name[*].field the
// candidate at top has its projection at top-1 and its owner at top-2.
type descendantStack []descendantFrame

// loc materializes only the path to a result, sharing prefixes across siblings.
func (stack descendantStack) loc(s *streamer, top int) *location {
	if stack[1].loc == nil {
		return nil
	}
	j := top
	for stack[j].loc == nil {
		j--
	}
	for j < top {
		parent, child := &stack[j], &stack[j+1]
		if parent.object {
			child.loc = parent.loc.child(&s.locs, string(child.name))
		} else {
			// The parent advanced its cursor when this frame was pushed.
			child.loc = parent.loc.elem(&s.locs, parent.index-1)
		}
		j++
	}
	return stack[top].loc
}

// rawScalar avoids a decode/encode round trip. Blocked results must outlive
// the decoder's next read, so the queue copies those scalars.
func (stack descendantStack) rawScalar(s *streamer, dest int) bool {
	raw, err := s.readRaw()
	if err != nil {
		return s.fail(err)
	}
	if dest == 0 {
		return s.yieldText(raw)
	}
	stack[dest].pending.addRaw(raw)
	return true
}

// walk reuses the streamer's frame stack and location arena for decoded
// containers. Only the output destination differs from an ordinary emit.
func (stack descendantStack) walk(s *streamer, i, dest int, v *Value, loc *location) bool {
	if dest == 0 {
		return s.emit(v, loc, i)
	}
	// The walk is synchronous: the stack cannot grow or resolve dest
	// until all results from this container have been queued.
	w := s.tailWalker()
	s.rest.pending = &stack[dest].pending
	w.start(loc)
	ok := w.walk(i, v)
	s.rest.pending = nil
	return ok
}

func (stack descendantStack) send(s *streamer, dest int, n Node) bool {
	if dest == 0 {
		return s.yieldNode(n)
	}
	stack[dest].pending.add(n)
	return true
}

func (stack descendantStack) resolve(s *streamer, i int) bool {
	f := &stack[i]
	f.resolved = true
	q := f.pending
	f.pending = pendingQueue{}
	if f.dest != 0 {
		stack[f.dest].pending.append(q)
		return true
	}
	if q.single.Value != nil && !s.yieldNode(q.single) {
		return false
	}
	for b := q.head; b != nil; b = b.next {
		for raw := b.raw; len(raw) > 0; {
			var scalar []byte
			scalar, raw, _ = bytes.Cut(raw, []byte{'\n'})
			if !s.yieldText(scalar[:len(scalar):len(scalar)]) {
				return false
			}
		}
		for _, n := range b.nodes {
			if !s.yieldNode(n) {
				return false
			}
		}
	}
	return true
}

// result consumes only the selected value. If it is a container, reuse its
// decoded tree for the descendant search inside it.
func (stack descendantStack) result(s *streamer, i int, name string, field bool, tail []tailStep) bool {
	top := len(stack) - 1
	f := &stack[top]
	dest := f.dest
	if field {
		f.fieldSeen = true
		// The projection belongs to the object owning ..name,
		// two levels above this wildcard candidate.
		dest = stack[top-2].dest
	}
	if s.yieldRaw != nil && len(tail) == 0 && scalarNext(s) {
		return stack.rawScalar(s, dest) && (field || stack.resolve(s, top))
	}
	v, err := s.decode()
	if err != nil {
		return s.fail(err)
	}
	child := stack.loc(s, top).child(&s.locs, name)
	out, outLoc := v, child
	if len(tail) > 0 {
		out, outLoc = applyTail(v, child, &s.locs, tail)
	}
	if out != nil && !stack.send(s, dest, Node{Value: out, loc: outLoc}) {
		return false
	}
	if !field && !stack.resolve(s, top) {
		return false
	}
	if v.Kind() != jsontext.KindBeginArray && v.Kind() != jsontext.KindBeginObject {
		return true
	}
	if f.projection {
		// In {"items":{"items":{"id":{"id":1}}}}, the outer result
		// is itself a wildcard candidate of the inner projection.
		if inner := v.Get(name); inner != nil {
			loc := child.child(&s.locs, name)
			if len(tail) > 0 {
				inner, loc = applyTail(inner, loc, &s.locs, tail)
			}
			if inner != nil && !stack.send(s, stack[top-1].dest, Node{Value: inner, loc: loc}) {
				return false
			}
		}
	}
	dest = f.dest
	if !f.resolved {
		dest = top
	}
	return stack.walk(s, i, dest, v, child)
}

func scalarNext(s *streamer) bool {
	kind := s.dec.PeekKind()
	return kind != jsontext.KindBeginObject && kind != jsontext.KindBeginArray
}

// wildcardChild emits a child of a container matched by ..name[*], then scans
// inside it for further descendant matches. If the child is also selected by
// the descendant segment itself (its member name is the descendant name), its
// own [*] expansion is placed before the pending results of the container's
// children, as RFC 9535 2.5.2 requires.
func (stack descendantStack) wildcardChild(s *streamer, i, top int, name string, match bool) bool {
	f := &stack[top]
	if match {
		f.matchSeen = true
	}
	if s.yieldRaw != nil && scalarNext(s) {
		return stack.rawScalar(s, stack[top-1].dest)
	}
	v, err := s.decode()
	if err != nil {
		return s.fail(err)
	}
	child := stack.child(s, top, name)
	if !stack.send(s, stack[top-1].dest, Node{Value: v, loc: child}) {
		return false
	}
	if match {
		var prefix pendingQueue
		switch v.Kind() {
		case jsontext.KindBeginArray:
			for j, e := range v.arr() {
				prefix.add(Node{Value: e, loc: child.elem(&s.locs, j)})
			}
		case jsontext.KindBeginObject:
			for _, m := range v.members() {
				prefix.add(Node{Value: m.Value, loc: child.child(&s.locs, m.Name)})
			}
		}
		f.pending.prepend(prefix)
	}
	if v.Kind() != jsontext.KindBeginArray && v.Kind() != jsontext.KindBeginObject {
		return true
	}
	return stack.walk(s, i, top, v, child)
}

func (stack descendantStack) child(s *streamer, top int, name string) *location {
	loc := stack.loc(s, top)
	if stack[top].object {
		return loc.child(&s.locs, name)
	}
	return loc.elem(&s.locs, stack[top].index)
}

// finishTail releases earlier descendants as soon as a singular tail hits
// or misses. Open frames on that path must bypass the former blocker, but
// still respect intervening objects waiting for their own ..name matches.
func (stack descendantStack) finishTail(s *streamer, owner int) bool {
	if !stack.resolve(s, owner) {
		return false
	}
	for j := owner + 1; j < len(stack); j++ {
		if stack[j].dest == owner {
			stack[j].dest = stack[owner].dest
		}
	}
	return true
}

// tailTarget consumes the final value selected by a static tail on a matched
// container, yields it to the owner's destination, and scans inside it for
// further descendant matches.
func (stack descendantStack) tailTarget(s *streamer, i, top, owner int, name string) bool {
	if s.yieldRaw != nil && scalarNext(s) {
		return stack.rawScalar(s, stack[owner].dest) && stack.finishTail(s, owner)
	}
	f := &stack[top]
	v, err := s.decode()
	if err != nil {
		return s.fail(err)
	}
	child := stack.child(s, top, name)
	if !stack.send(s, stack[owner].dest, Node{Value: v, loc: child}) || !stack.finishTail(s, owner) {
		return false
	}
	if v.Kind() != jsontext.KindBeginArray && v.Kind() != jsontext.KindBeginObject {
		return true
	}
	dest := f.dest
	if f.object && !f.resolved {
		dest = top
	}
	return stack.walk(s, i, dest, v, child)
}

func (s *streamer) descendTokens(i int, loc *location, plan descendantPlan) bool {
	kind := s.dec.PeekKind()
	if kind != jsontext.KindBeginObject && kind != jsontext.KindBeginArray {
		return s.skip()
	}
	if !s.delim() {
		return false
	}
	stack := append(s.descStack[:0], descendantFrame{}, descendantFrame{loc: loc, object: kind == jsontext.KindBeginObject})
	defer func() {
		// Popped frames were cleared on the normal path; this also releases
		// any pending results and locations on error or early stop. Don't
		// retain a large stack after a single unusually deep subtree.
		if cap(stack) <= 64 {
			clear(stack)
			s.descStack = stack[:0]
		} else {
			s.descStack = nil
		}
	}()
	// PeekKind invalidates the name token. Keep the active path's keys in
	// scratch space, converting them to strings only when building locations.
	keys := s.name[:0]
	for len(stack) > 1 {
		top := len(stack) - 1
		f := &stack[top]
		kind = s.dec.PeekKind()
		if kind == jsontext.KindEndObject || kind == jsontext.KindEndArray {
			if !s.delim() || !stack.resolve(s, top) {
				return false
			}
			if f.tailOwner != 0 && !stack.finishTail(s, f.tailOwner) {
				return false
			}
			if f.blockOwner && !stack.resolve(s, top-1) {
				return false
			}
			keys = keys[:len(keys)-len(f.name)]
			*f = descendantFrame{}
			stack = stack[:top]
			continue
		}

		var match, tailMatch bool
		var key []byte
		if f.object {
			tok, err := s.dec.ReadToken()
			if err != nil {
				return s.fail(err)
			}
			if plan.kind == descWildcardField && stack[top-1].projection && !f.fieldSeen && tok.String() == plan.field {
				if !stack.result(s, i, plan.field, true, plan.tail) {
					return false
				}
				continue
			}
			if loc != nil {
				s.name = append(keys, tok.String()...)
				keys = s.name[:len(keys)]
				key = s.name[len(keys):]
				match = !f.resolved && string(key) == plan.name
				tailMatch = f.tailOwner != 0 && string(key) == f.tail[0].name
			} else {
				match = !f.resolved && tok.String() == plan.name
				tailMatch = f.tailOwner != 0 && tok.String() == f.tail[0].name
			}
			if match && plan.kind == descName {
				if !stack.result(s, i, plan.name, false, nil) {
					return false
				}
				continue
			}
			kind = s.dec.PeekKind()
		}
		if f.wildcardAll {
			if !stack.wildcardChild(s, i, top, string(key), match && !f.matchSeen) {
				return false
			}
			if !f.object {
				f.index++
			}
			continue
		}

		// A static step cannot itself match ..name (see staticTailSteps).
		var tail []tailStep
		var owner int
		if match && plan.kind == descNameTail {
			tail, owner = plan.tail, top
		} else if f.tailOwner != 0 {
			step := f.tail[0]
			if tailMatch || !f.object && f.index == step.index {
				tail, owner = f.tail[1:], f.tailOwner
				f.tail, f.tailOwner = nil, 0
				if len(tail) == 0 {
					if !stack.tailTarget(s, i, top, owner, step.name) {
						return false
					}
					if !f.object {
						f.index++
					}
					continue
				}
			}
		}
		if owner != 0 && (kind == jsontext.KindBeginArray || kind == jsontext.KindBeginObject) {
			want := jsontext.KindBeginArray
			if tail[0].index == locNameIndex {
				want = jsontext.KindBeginObject
			}
			if kind != want {
				if !stack.finishTail(s, owner) {
					return false
				}
				tail, owner = nil, 0
			}
		}
		if kind != jsontext.KindBeginObject && kind != jsontext.KindBeginArray {
			if !s.skip() {
				return false
			}
			if owner != 0 {
				if !stack.finishTail(s, owner) {
					return false
				}
			} else if match && !stack.resolve(s, top) {
				return false
			}
			if !f.object {
				f.index++
			}
			continue
		}
		if !s.delim() {
			return false
		}
		next := descendantFrame{object: kind == jsontext.KindBeginObject, dest: f.dest}
		if f.object {
			next.name = key
			keys = keys[:len(keys)+len(key)]
			if !f.resolved {
				next.dest = top
			}
		} else {
			f.index++
		}
		next.tail, next.tailOwner = tail, owner
		if match {
			next.projection = plan.kind == descWildcardField
			next.wildcardAll = plan.kind == descNameWildcard
			next.blockOwner = next.projection || next.wildcardAll
		}
		stack = append(stack, next)
	}
	return true
}

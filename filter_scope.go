package jsonpath

import (
	"encoding/json/jsontext"
	"unsafe"
)

// valueArena is the reusable result storage used while a filter tests one
// candidate. Allocations are carved from typed chunks that never move, so
// pointers to Values, members, elements and text remain valid while a later
// chunk is added. A checkpoint records the bump positions of all chunks:
//
//   - A rejected candidate rolls back to the checkpoint. Its storage is then
//     reused by the next candidate without allocating.
//   - An accepted candidate commits simply by leaving the bump positions
//     advanced. Its Values become part of the result storage, with no copy out
//     of a scratch buffer.
//
// Committed and rejected candidates share the same arena. Rolled-back slots
// may still contain pointers into the arena, but later allocations overwrite
// them before they are read again. Custom functions and global caches that may
// retain candidate Values or text are excluded from scoped decoding (see
// exprBlocksTemp), so no reference outside the candidate can observe rolled
// back slots.
type valueArena struct {
	values      [][]Value
	valuesState arenaState

	elems      [][]*Value
	elemsState arenaState

	members      [][]Member
	membersState arenaState

	texts      [][]byte
	textsState arenaState

	// pendingNames holds member names allocated by the current scope. They
	// enter the decoder's name cache only when the candidate commits, so a
	// rolled-back name never becomes a stale cache entry.
	pendingNames []string
}

const (
	arenaValueChunk     = 32
	arenaElemChunk      = 32
	arenaMemberChunk    = 16
	arenaTextChunk      = 128
	arenaMaxValueChunk  = 1024
	arenaMaxElemChunk   = 1024
	arenaMaxMemberChunk = 512
	arenaMaxTextChunk   = 16 << 10
)

// arenaState is the bump position and committed baseline of one arena
// category. The baseline is where a new scope starts; when no scope is active
// the bump position always equals it.
type arenaState struct {
	chunk     int
	used      int
	baseChunk int
	baseUsed  int
}

// commit advances the baseline over the allocations of a passing candidate,
// making them part of the result storage.
func (a *valueArena) commit() {
	if s := &a.valuesState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.baseChunk, s.baseUsed = s.chunk, s.used
	}
	if s := &a.elemsState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.baseChunk, s.baseUsed = s.chunk, s.used
	}
	if s := &a.membersState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.baseChunk, s.baseUsed = s.chunk, s.used
	}
	if s := &a.textsState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.baseChunk, s.baseUsed = s.chunk, s.used
	}
}

// rollback restores the bump positions to the baseline. Chunks allocated
// during the candidate are kept for reuse: the allocator advances to them
// again when the earlier chunks fill up.
func (a *valueArena) rollback() {
	if s := &a.valuesState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.chunk, s.used = s.baseChunk, s.baseUsed
	}
	if s := &a.elemsState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.chunk, s.used = s.baseChunk, s.baseUsed
	}
	if s := &a.membersState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.chunk, s.used = s.baseChunk, s.baseUsed
	}
	if s := &a.textsState; s.chunk != s.baseChunk || s.used != s.baseUsed {
		s.chunk, s.used = s.baseChunk, s.baseUsed
	}
}

// arenaAlloc returns a slice of n entries from the reusable chunks, advancing
// to the next chunk (or adding one) when the current chunk cannot hold it.
// New chunks start at minSize and double up to maxSize, so a scratch-only
// decode stays small while a stream committing many results allocates chunks
// logarithmically rather than once per candidate.
func arenaAlloc[T any](chunks *[][]T, state *arenaState, n, minSize, maxSize int) []T {
	for {
		if state.chunk < len(*chunks) {
			c := (*chunks)[state.chunk]
			if len(c)-state.used >= n {
				out := c[state.used : state.used+n]
				state.used += n
				return out
			}
			state.chunk++
			state.used = 0
			continue
		}
		size := minSize
		if len(*chunks) > 0 {
			prev := len((*chunks)[len(*chunks)-1])
			if doubled := 2 * prev; doubled > size {
				size = doubled
			}
		}
		if size > maxSize {
			size = maxSize
		}
		if n > size {
			size = n
		}
		c := make([]T, size)
		*chunks = append(*chunks, c)
		state.chunk = len(*chunks) - 1
		state.used = n
		return c[:n]
	}
}

// newValue returns a reusable Value slot from the arena.
func (a *valueArena) newValue() *Value {
	s := &a.valuesState
	if s.chunk < len(a.values) {
		c := a.values[s.chunk]
		if s.used < len(c) {
			v := &c[s.used]
			s.used++
			return v
		}
	}
	return a.newValueSlow()
}

func (a *valueArena) newValueSlow() *Value {
	return &arenaAlloc(&a.values, &a.valuesState, 1, arenaValueChunk, arenaMaxValueChunk)[0]
}

// text returns a copy of b in the arena's text storage. The copy stays valid
// until the candidate that allocated it is rolled back.
func (a *valueArena) text(b []byte) string {
	n := len(b)
	if n == 0 {
		return ""
	}
	s := &a.textsState
	if s.chunk < len(a.texts) {
		c := a.texts[s.chunk]
		if len(c)-s.used >= n {
			dst := c[s.used : s.used+n]
			s.used += n
			copy(dst, b)
			return unsafe.String(&dst[0], n)
		}
	}
	return a.textSlow(b)
}

func (a *valueArena) textSlow(b []byte) string {
	n := len(b)
	dst := arenaAlloc(&a.texts, &a.textsState, n, arenaTextChunk, arenaMaxTextChunk)
	copy(dst, b)
	return unsafe.String(&dst[0], n)
}

// arrayOf returns an array Value holding a copy of elems in the arena.
func (a *valueArena) arrayOf(elems []*Value) *Value {
	n := len(elems)
	if n == 0 {
		return emptyArray
	}
	s := &a.elemsState
	if s.chunk < len(a.elems) {
		c := a.elems[s.chunk]
		if len(c)-s.used >= n {
			dst := c[s.used : s.used+n]
			s.used += n
			copy(dst, elems)
			v := a.newValue()
			*v = Value{kind: jsontext.KindBeginArray, l: valueLen(n), p: unsafe.Pointer(unsafe.SliceData(dst))}
			return v
		}
	}
	return a.arrayOfSlow(elems)
}

func (a *valueArena) arrayOfSlow(elems []*Value) *Value {
	n := len(elems)
	dst := arenaAlloc(&a.elems, &a.elemsState, n, arenaElemChunk, arenaMaxElemChunk)
	copy(dst, elems)
	v := a.newValue()
	*v = Value{kind: jsontext.KindBeginArray, l: valueLen(n), p: unsafe.Pointer(unsafe.SliceData(dst))}
	return v
}

// objectOf returns an object Value holding a copy of members in the arena.
// Objects wider than indexThreshold get the same index slot before their first
// member as a persistent object, so lookups remain valid; the slot is cleared
// for every new object because the storage is reused.
func (a *valueArena) objectOf(members []Member) *Value {
	n := len(members)
	if n == 0 {
		return emptyObject
	}
	need := n
	if n > indexThreshold {
		need++
	}
	s := &a.membersState
	if s.chunk < len(a.members) {
		c := a.members[s.chunk]
		if len(c)-s.used >= need {
			dst := c[s.used : s.used+need]
			s.used += need
			if n > indexThreshold {
				dst[0] = Member{}
				dst = dst[1:]
			}
			copy(dst, members)
			v := a.newValue()
			*v = Value{kind: jsontext.KindBeginObject, l: valueLen(n), p: unsafe.Pointer(unsafe.SliceData(dst))}
			return v
		}
	}
	return a.objectOfSlow(members)
}

func (a *valueArena) objectOfSlow(members []Member) *Value {
	n := len(members)
	var dst []Member
	if n > indexThreshold {
		raw := arenaAlloc(&a.members, &a.membersState, n+1, arenaMemberChunk, arenaMaxMemberChunk)
		raw[0] = Member{}
		dst = raw[1:]
	} else {
		dst = arenaAlloc(&a.members, &a.membersState, n, arenaMemberChunk, arenaMaxMemberChunk)
	}
	copy(dst, members)
	v := a.newValue()
	*v = Value{kind: jsontext.KindBeginObject, l: valueLen(n), p: unsafe.Pointer(unsafe.SliceData(dst))}
	return v
}

// Scoped decoding uses the arena baseline stored in d.arena: beginScope marks
// the decoder as scoped without copying a checkpoint, endScope either commits
// the candidate (advancing the baseline over its allocations) or rolls back to
// the existing baseline. Scopes do not nest.
func (d *valueDecoder) beginScope() {
	d.beginScopeWithAlias(false)
}

// beginScratch is beginScope for a decoded value that is only tested and is
// always rolled back. Number text may then point into the validated input text
// instead of being copied into the arena, since nothing decoded in the scope
// becomes a result.
func (d *valueDecoder) beginScratch() {
	d.beginScopeWithAlias(true)
}

func (d *valueDecoder) beginScopeWithAlias(alias bool) {
	if d.arena == nil {
		d.arena = new(valueArena)
	}
	d.arena.pendingNames = d.arena.pendingNames[:0]
	d.scoped = true
	d.scopeAlias = alias
}

// endScope finishes a scoped decode. A rolled-back candidate returns its arena
// slots for reuse by the next candidate; a committed candidate keeps them as
// its persistent result storage and may publish its member names to the cache.
func (d *valueDecoder) endScope(keep bool) {
	if keep {
		d.arena.commit()
		for _, name := range d.arena.pendingNames {
			h := nameHash(name)
			d.names[h] = name
		}
		if len(d.arena.pendingNames) > 0 {
			d.namesUsed = true
		}
	} else {
		d.arena.rollback()
	}
	d.arena.pendingNames = d.arena.pendingNames[:0]
	d.scoped = false
	d.scopeAlias = false
}

// exprBlocksTemp reports whether the compiled expression can call a user
// function or can pass a non-literal match()/search() pattern to the global
// regexp cache. Scoped result decoding is not used then, so a candidate Value
// is never handed to a custom function (which may retain it) and its text never
// enters a cache that outlives the candidate.
func exprBlocksTemp(e logicalExpr) bool {
	switch e := e.(type) {
	case orExpr:
		for _, x := range e {
			if exprBlocksTemp(x) {
				return true
			}
		}
	case andExpr:
		for _, x := range e {
			if exprBlocksTemp(x) {
				return true
			}
		}
	case notExpr:
		return exprBlocksTemp(e.x)
	case existsExpr:
		return queryBlocksTemp(e.q)
	case compareExpr:
		return valueExprBlocksTemp(e.left) || valueExprBlocksTemp(e.right)
	case funcLogicalExpr:
		return callBlocksTemp(e.call)
	case funcExistsExpr:
		return callBlocksTemp(e.call)
	}
	return false
}

func valueExprBlocksTemp(v valueExpr) bool {
	switch v := v.(type) {
	case singularQueryExpr:
		return queryBlocksTemp(v.q)
	case funcValueExpr:
		return callBlocksTemp(v.call)
	}
	return false
}

func nodesExprBlocksTemp(n nodesExpr) bool {
	switch n := n.(type) {
	case queryNodesExpr:
		return queryBlocksTemp(n.q)
	case funcNodesExpr:
		return callBlocksTemp(n.call)
	}
	return false
}

func callBlocksTemp(c *funcCall) bool {
	if c == nil {
		return false
	}
	if c.kind == notBuiltin {
		return true
	}
	if (c.kind == builtinMatch || c.kind == builtinSearch) && !c.reLiteral {
		// A non-literal pattern may be decoded from the scoped candidate;
		// cachedIRegexp stores the pattern string globally.
		return true
	}
	for _, a := range c.args {
		switch a.typ {
		case ValueType:
			if valueExprBlocksTemp(a.value) {
				return true
			}
		case LogicalType:
			if exprBlocksTemp(a.logical) {
				return true
			}
		case NodesType:
			if nodesExprBlocksTemp(a.nodes) {
				return true
			}
		}
	}
	return queryBlocksTemp(c.valueQuery)
}

func selectorBlocksTemp(sel selector) bool {
	switch sel := sel.(type) {
	case *filterSelector:
		return exprBlocksTemp(sel.expr)
	case *nameSelector, wildcardSelector, *indexSelector, *sliceSelector:
		return false
	default:
		// An unknown selector might carry a nested expression; block the
		// scoped storage rather than risk handing out a rolled back Value.
		return true
	}
}

func queryBlocksTemp(q *query) bool {
	if q == nil {
		return false
	}
	for _, seg := range q.segments {
		for _, sel := range seg.selectors {
			if selectorBlocksTemp(sel) {
				return true
			}
		}
	}
	return false
}

package jsonpath

import (
	"encoding/json/jsontext"
	"math"
	"strconv"
	"unicode/utf8"
)

// Node is a JSON value together with its location in the queried document.
type Node struct {
	Value *Value
	loc   *location
}

// location is an immutable path suffix linked to a precomputed prefix.
// A nil *location means the location is not tracked.
//
// With a parent, index is either a resolved non-negative array index, or
// locNameIndex with text holding a member name (including the empty name).
// Without a parent, text holds a Normalized Path followed by its JSON Pointer,
// and index is the byte offset between them. The root is the prefix "$" + "".
// This keeps both dynamic steps and static prefixes in four machine words,
// without a separate tag or static-path allocation.
type location struct {
	parent *location
	text   string
	index  int
}

const (
	locNameIndex   = -1
	pathBufferSize = 256
)

var rootLocation = &location{text: "$", index: 1}

// staticStep reports whether the child that segment s selects is known at parse
// time, and returns that step of the path (without its parent). This is the
// only place that decides it: only a single name selector or a single
// non-negative index selector qualifies. A negative index is resolved against
// the length of the array, and every other selector may select any child.
func staticStep(s *segment) (location, bool) {
	if s.descendant || len(s.selectors) != 1 {
		return location{}, false
	}
	switch sel := s.selectors[0].(type) {
	case *nameSelector:
		return location{text: sel.name, index: locNameIndex}, true
	case *indexSelector:
		// An index beyond the range of int cannot select an element.
		if sel.index >= 0 && sel.index <= math.MaxInt {
			return location{index: int(sel.index)}, true
		}
	}
	return location{}, false
}

// staticHead returns the number of leading segments of segs for which
// staticStep holds: the ones whose path is known at parse time from the root.
func staticHead(segs []*segment) int {
	n := 0
	for n < len(segs) {
		if _, ok := staticStep(segs[n]); !ok {
			break
		}
		n++
	}
	return n
}

// staticTail returns the index of the first of the trailing segments of segs
// for which staticStep holds, or len(segs) if there is none. Such a chain
// selects at most one descendant of the node it starts from, which a streamed
// query finds without decoding the rest of that node, see compilePathPlan.
func staticTail(segs []*segment) int {
	n := len(segs)
	for n > 0 {
		if _, ok := staticStep(segs[n-1]); !ok {
			break
		}
		n--
	}
	return n
}

// staticLocations computes, once at parse time, the locations that a query
// made of segs can share across evaluations, from the leading segments for
// which staticStep holds:
//
//   - whole is the location of the node the query selects when all of segs
//     are such segments (and there is at least one), and nil otherwise.
//   - Otherwise, prefixLen is the number of leading such segments and
//     prefixLoc the location of the node they select from the root, or 0 and
//     nil if there is none.
//
// Both whole and prefixLoc are precomputed anchors, not chains of steps. They
// are immutable and shared across evaluations and goroutines; dynamic suffixes
// only point to them, and formatting copies the prefix without re-escaping it.
func staticLocations(segs []*segment) (whole *location, prefixLen int, prefixLoc *location) {
	prefixLen = staticHead(segs)
	if prefixLen == 0 {
		return nil, 0, nil
	}
	head := segs[:prefixLen]
	size := 1 // '$'
	for _, s := range head {
		step, _ := staticStep(s)
		if step.index == locNameIndex {
			size += normalizedNameLen(step.text) + pointerTokenLen(step.text)
		} else {
			size += 3 + 2*intLen(step.index)
		}
	}
	b := make([]byte, 1, size)
	b[0] = '$'
	for _, s := range head {
		step, _ := staticStep(s)
		if step.index == locNameIndex {
			b = appendNormalizedName(b, step.text)
		} else {
			b = append(b, '[')
			b = strconv.AppendInt(b, int64(step.index), 10)
			b = append(b, ']')
		}
	}
	split := len(b)
	for _, s := range head {
		step, _ := staticStep(s)
		if step.index == locNameIndex {
			b = appendPointerToken(b, step.text)
		} else {
			b = append(b, '/')
			b = strconv.AppendInt(b, int64(step.index), 10)
		}
	}
	mustFill(b, size)
	l := &location{text: string(b), index: split}
	if prefixLen == len(segs) {
		return l, 0, nil
	}
	return nil, prefixLen, l
}

// locArena allocates the locations of the nodes one evaluation visits.
//
// A location is immutable once built but is referenced by the results, so the
// arena never reuses one: it only appends. Allocating by chunk keeps a query
// that selects many nodes from calling the allocator once per visited node,
// while the first locDirect locations are allocated one by one so that the many
// queries that select a handful of nodes do not reserve a chunk.
type locArena struct {
	direct int        // number of locations allocated one by one
	chunk  []location // current chunk, used from locDirect on
	used   int        // number of locations used in chunk
}

const (
	locDirect       = 8   // locations allocated one by one before using chunks
	locChunkMinSize = 32  // locations in the first chunk
	locChunkMaxSize = 512 // locations in the largest chunk
)

func (a *locArena) new(l location) *location {
	// The first locations are allocated one by one. l is a copy of the
	// caller's argument, and the address of the parameter is never taken, so
	// it does not escape and no allocation happens on the chunk path.
	if a.direct < locDirect {
		a.direct++
		p := new(location)
		*p = l
		return p
	}
	if a.used == len(a.chunk) {
		// The chunks grow geometrically: a query that selects a few more nodes
		// than locDirect does not reserve a full chunk, and one that selects
		// many nodes allocates in large ones.
		a.chunk = make([]location, min(max(2*len(a.chunk), locChunkMinSize), locChunkMaxSize))
		a.used = 0
	}
	p := &a.chunk[a.used]
	a.used++
	*p = l
	return p
}

// child returns the location of the child of l that has the given name, or nil
// if the location of l itself is not tracked.
func (loc *location) child(a *locArena, name string) *location {
	if loc == nil {
		return nil
	}
	return a.new(location{parent: loc, text: name, index: locNameIndex})
}

// elem is like child for the element of an array at index i.
func (loc *location) elem(a *locArena, i int) *location {
	if loc == nil {
		return nil
	}
	return a.new(location{parent: loc, index: i})
}

// NormalizedPath returns the Normalized Path (RFC 9535 Section 2.7) of the
// node, such as $['store']['book'][0]. It returns "" if the location of the
// node is not tracked (nodes passed to function extensions).
//
// Dynamic steps are written backwards into a stack buffer in one pass. On
// overflow, only unwritten ancestors are measured to allocate exact heap space;
// the written suffix and overflowing step's length are reused.
func (n Node) NormalizedPath() string {
	if n.loc == nil {
		return ""
	}
	if n.loc.parent == nil {
		return n.loc.text[:n.loc.index]
	}
	return n.loc.normalizedPath()
}

func (loc *location) normalizedPath() string {
	var buf [pathBufferSize]byte
	b := buf[:]
	end := len(b)
	l := loc
	for l.parent != nil {
		if l.index == locNameIndex {
			size := normalizedNameLen(l.text)
			if size >= end {
				return l.normalizedPathRest(size, b[end:])
			}
			start := end - size
			mustFill(appendNormalizedName(b[start:start:end], l.text), size)
			end = start
		} else {
			size := 2 + intLen(l.index)
			if size >= end {
				return l.normalizedPathRest(size, b[end:])
			}
			start := end - size
			b[start] = '['
			writeInt(b[start+1:end-1], l.index)
			b[end-1] = ']'
			end = start
		}
		l = l.parent
	}
	path := l.text[:l.index]
	if len(path) > end {
		out := make([]byte, len(path)+len(b)-end)
		copy(out, path)
		copy(out[len(path):], b[end:])
		return string(out)
	}
	end -= len(path)
	copy(b[end:], path)
	return string(b[end:])
}

// normalizedPathRest reuses the written suffix and the overflowing step's
// length, and measures only its ancestors to allocate an exact-sized buffer.
func (loc *location) normalizedPathRest(firstSize int, suffix []byte) string {
	prefix := loc.parent
	size := firstSize + len(suffix)
	for prefix.parent != nil {
		if prefix.index == locNameIndex {
			size += normalizedNameLen(prefix.text)
		} else {
			size += 2 + intLen(prefix.index)
		}
		prefix = prefix.parent
	}
	path := prefix.text[:prefix.index]
	size += len(path)
	b := make([]byte, size)
	end := size - len(suffix)
	copy(b[end:], suffix)
	start := end - firstSize
	if loc.index == locNameIndex {
		mustFill(appendNormalizedName(b[start:start:end], loc.text), firstSize)
	} else {
		b[start] = '['
		writeInt(b[start+1:end-1], loc.index)
		b[end-1] = ']'
	}
	end = start
	for l := loc.parent; l.parent != nil; l = l.parent {
		if l.index == locNameIndex {
			size := normalizedNameLen(l.text)
			start := end - size
			mustFill(appendNormalizedName(b[start:start:end], l.text), size)
			end = start
		} else {
			start := end - 2 - intLen(l.index)
			b[start] = '['
			writeInt(b[start+1:end-1], l.index)
			b[end-1] = ']'
			end = start
		}
	}
	copy(b, path)
	return string(b)
}

// Pointer returns the location of the node as a JSON Pointer (RFC 6901).
// It returns "" both for the root node and for untracked locations; use
// [Node.NormalizedPath], which returns "$" for the root, to tell them apart.
func (n Node) Pointer() jsontext.Pointer {
	if n.loc == nil {
		return ""
	}
	if n.loc.parent == nil {
		return jsontext.Pointer(n.loc.text[n.loc.index:])
	}
	return n.loc.pointer()
}

func (loc *location) pointer() jsontext.Pointer {
	var buf [pathBufferSize]byte
	b := buf[:]
	end := len(b)
	l := loc
	for l.parent != nil {
		if l.index == locNameIndex {
			size := pointerTokenLen(l.text)
			if size > end {
				return jsontext.Pointer(l.pointerRest(size, b[end:]))
			}
			start := end - size
			mustFill(appendPointerToken(b[start:start:end], l.text), size)
			end = start
		} else {
			size := 1 + intLen(l.index)
			if size > end {
				return jsontext.Pointer(l.pointerRest(size, b[end:]))
			}
			start := end - size
			b[start] = '/'
			writeInt(b[start+1:end], l.index)
			end = start
		}
		l = l.parent
	}
	path := l.text[l.index:]
	if len(path) > end {
		out := make([]byte, len(path)+len(b)-end)
		copy(out, path)
		copy(out[len(path):], b[end:])
		return jsontext.Pointer(out)
	}
	end -= len(path)
	copy(b[end:], path)
	return jsontext.Pointer(b[end:])
}

// pointerRest is the JSON Pointer counterpart of normalizedPathRest.
func (loc *location) pointerRest(firstSize int, suffix []byte) string {
	prefix := loc.parent
	size := firstSize + len(suffix)
	for prefix.parent != nil {
		if prefix.index == locNameIndex {
			size += pointerTokenLen(prefix.text)
		} else {
			size += 1 + intLen(prefix.index)
		}
		prefix = prefix.parent
	}
	path := prefix.text[prefix.index:]
	size += len(path)
	b := make([]byte, size)
	end := size - len(suffix)
	copy(b[end:], suffix)
	start := end - firstSize
	if loc.index == locNameIndex {
		mustFill(appendPointerToken(b[start:start:end], loc.text), firstSize)
	} else {
		b[start] = '/'
		writeInt(b[start+1:end], loc.index)
	}
	end = start
	for l := loc.parent; l.parent != nil; l = l.parent {
		if l.index == locNameIndex {
			size := pointerTokenLen(l.text)
			start := end - size
			mustFill(appendPointerToken(b[start:start:end], l.text), size)
			end = start
		} else {
			start := end - 1 - intLen(l.index)
			b[start] = '/'
			writeInt(b[start+1:end], l.index)
			end = start
		}
	}
	copy(b, path)
	return string(b)
}

// intLen returns the number of decimal digits of a non-negative index.
func intLen(i int) int {
	n := 1
	for ; i >= 10; i /= 10 {
		n++
	}
	return n
}

// mustFill checks w, the text appended to b[start:start:end] for a location
// step whose length was computed as n = end-start. The capacity of that slice
// is n, so append wrote into b only if len(w) == n; otherwise the length and
// append functions disagree, and the location would be silently corrupted.
func mustFill(w []byte, n int) {
	if len(w) != n {
		panic("jsonpath: internal error: location length mismatch")
	}
}

// writeInt writes the decimal digits of i into dst, which must have exactly
// intLen(i) bytes, without allocating.
func writeInt(dst []byte, i int) {
	for j := len(dst) - 1; j >= 0; j-- {
		dst[j] = byte('0' + i%10)
		i /= 10
	}
}

// normalizedEscapeIndex returns the first byte that needs escaping, or len(name).
func normalizedEscapeIndex(name string) int {
	for i := 0; i < len(name); i++ {
		if c := name[i]; c < 0x20 || c == '\'' || c == '\\' {
			return i
		}
	}
	return len(name)
}

// normalizedNameLen returns the number of bytes appendNormalizedName writes
// for name. Only ASCII bytes need escaping; all other bytes are copied as is.
func normalizedNameLen(name string) int {
	n := 4 + len(name) // [' ']
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == '\'' || c == '\\' {
			switch c {
			case '\b', '\f', '\n', '\r', '\t', '\'', '\\':
				n++
			default:
				n += 5 // \u00XX replaces one byte with six
			}
		}
	}
	return n
}

// plainName reports whether name is ASCII and has no byte that a JSON Pointer
// token must escape, which is the case of most member names. Only then can the
// bytes be copied as they are: [jsontext.Pointer.AppendToken] replaces invalid
// UTF-8 with the replacement character, which needs the rune loop.
func plainName(name string) bool {
	for i := 0; i < len(name); i++ {
		if c := name[i]; c >= utf8.RuneSelf || c == '~' || c == '/' {
			return false
		}
	}
	return true
}

// pointerTokenLen returns the number of bytes appendPointerToken writes for
// name: a leading '/' and the escapes of RFC 6901 Section 3.
func pointerTokenLen(name string) int {
	if plainName(name) {
		return 1 + len(name)
	}
	n := 1
	for _, r := range name {
		if r == '~' || r == '/' {
			n += 2
		} else {
			n += utf8.RuneLen(r) // invalid UTF-8 decodes to RuneError, 3 bytes
		}
	}
	return n
}

// appendPointerToken appends the JSON Pointer token of name, which is what
// [jsontext.Pointer.AppendToken] does. It writes pointerTokenLen(name) bytes.
func appendPointerToken(b []byte, name string) []byte {
	b = append(b, '/')
	if plainName(name) {
		return append(b, name...)
	}
	for _, r := range name {
		switch r {
		case '~':
			b = append(b, '~', '0')
		case '/':
			b = append(b, '~', '1')
		default:
			b = utf8.AppendRune(b, r)
		}
	}
	return b
}

// appendNormalizedName appends the Normalized Path name selector of name. It
// writes normalizedNameLen(name) bytes.
func appendNormalizedName(b []byte, name string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '[', '\'')
	start := 0
	for i := normalizedEscapeIndex(name); i < len(name); i++ {
		c := name[i]
		if c >= 0x20 && c != '\'' && c != '\\' {
			continue
		}
		b = append(b, name[start:i]...)
		switch c {
		case '\b':
			b = append(b, '\\', 'b')
		case '\f':
			b = append(b, '\\', 'f')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		case '\'':
			b = append(b, '\\', '\'')
		case '\\':
			b = append(b, '\\', '\\')
		default:
			b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xF])
		}
		start = i + 1
	}
	b = append(b, name[start:]...)
	return append(b, '\'', ']')
}

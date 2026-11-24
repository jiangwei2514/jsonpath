package jsonpath

import (
	"encoding/json/jsontext"
	"math"
	"unicode/utf8"
)

// Node is a JSON value together with its location in the queried document.
type Node struct {
	Value *Value
	loc   *location
}

// location is a linked list from a node up to the root of the document.
// A nil *location means the location is not tracked.
type location struct {
	parent *location
	name   string
	index  int
	isName bool
	// static holds the path of the node when it was selected by a query whose
	// path does not depend on the document, see staticLocations. The fields
	// above are then unused, and the node is not part of a linked list.
	static *staticPath
}

// staticPath is the location of a node selected by a query made only of
// segments for which staticStep holds. Such a path does not depend on the
// document, so the parser builds it once and every node the query selects
// shares it.
type staticPath struct {
	normalized string           // Normalized Path (RFC 9535 Section 2.7)
	pointer    jsontext.Pointer // JSON Pointer (RFC 6901)
}

var rootLocation = &location{}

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
		return location{name: sel.name, isName: true}, true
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
// query finds without decoding the rest of that node, see markDirect.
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
//     are such segments (and there is at least one), and nil otherwise. It
//     carries the precomputed paths (see staticPath).
//   - Otherwise, prefixLen is the number of leading such segments and
//     prefixLoc the location of the node they select from the root, or 0 and
//     nil if there is none.
//
// The returned locations are immutable: they can be shared by every node and
// every evaluation, across goroutines. The locations the walker creates below
// prefixLoc only point to it.
func staticLocations(segs []*segment) (whole *location, prefixLen int, prefixLoc *location) {
	l := rootLocation
	for _, s := range segs[:staticHead(segs)] {
		step, _ := staticStep(s)
		step.parent = l
		l = &step
		prefixLen++
	}
	switch {
	case prefixLen == 0:
		return nil, 0, nil
	case prefixLen < len(segs):
		return nil, prefixLen, l
	}
	n := Node{loc: l}
	return &location{static: &staticPath{
		normalized: n.NormalizedPath(),
		pointer:    n.Pointer(),
	}}, 0, nil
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
func (l *location) child(a *locArena, name string) *location {
	if l == nil {
		return nil
	}
	return a.new(location{parent: l, name: name, isName: true})
}

// elem is like child for the element of an array at index i.
func (l *location) elem(a *locArena, i int) *location {
	if l == nil {
		return nil
	}
	return a.new(location{parent: l, index: i})
}

// NormalizedPath returns the Normalized Path (RFC 9535 Section 2.7) of the
// node, such as $['store']['book'][0]. It returns "" if the location of the
// node is not tracked (nodes passed to function extensions).
//
// The path is written backwards into a buffer of the exact size: the steps
// are stored from the node up to the root, so building it front to back would
// need an intermediate slice of steps.
func (n Node) NormalizedPath() string {
	if n.loc == nil {
		return ""
	}
	if sp := n.loc.static; sp != nil {
		return sp.normalized
	}
	size := 1 // '$'
	for l := n.loc; l != nil && l.parent != nil; l = l.parent {
		if l.isName {
			size += normalizedNameLen(l.name)
		} else {
			size += 2 + intLen(l.index)
		}
	}
	b := make([]byte, size)
	for l, end := n.loc, size; l != nil && l.parent != nil; l = l.parent {
		if l.isName {
			start := end - normalizedNameLen(l.name)
			mustFill(appendNormalizedName(b[start:start:end], l.name), end-start)
			end = start
		} else {
			start := end - 2 - intLen(l.index)
			b[start] = '['
			writeInt(b[start+1:end-1], l.index)
			b[end-1] = ']'
			end = start
		}
	}
	b[0] = '$'
	return string(b)
}

// Pointer returns the location of the node as a JSON Pointer (RFC 6901).
// It returns "" both for the root node and for untracked locations; use
// [Node.NormalizedPath], which returns "$" for the root, to tell them apart.
func (n Node) Pointer() jsontext.Pointer {
	if n.loc == nil {
		return ""
	}
	if sp := n.loc.static; sp != nil {
		return sp.pointer
	}
	size := 0
	for l := n.loc; l != nil && l.parent != nil; l = l.parent {
		if l.isName {
			size += pointerTokenLen(l.name)
		} else {
			size += 1 + intLen(l.index)
		}
	}
	if size == 0 {
		return ""
	}
	b := make([]byte, size)
	for l, end := n.loc, size; l != nil && l.parent != nil; l = l.parent {
		if l.isName {
			start := end - pointerTokenLen(l.name)
			mustFill(appendPointerToken(b[start:start:end], l.name), end-start)
			end = start
		} else {
			start := end - 1 - intLen(l.index)
			b[start] = '/'
			writeInt(b[start+1:end], l.index)
			end = start
		}
	}
	return jsontext.Pointer(b)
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

// needsNormalizedEscape reports whether name has a byte that a Normalized Path
// must escape: a control character, a single quote or a backslash.
//
// Scanning bytes is the same as scanning runes here: the bytes of a multi-byte
// rune are all >= 0x80, so a rune that needs an escape is always written as the
// single ASCII byte this finds. Invalid UTF-8 is copied as it is either way.
func needsNormalizedEscape(name string) bool {
	for i := 0; i < len(name); i++ {
		if c := name[i]; c < 0x20 || c == '\'' || c == '\\' {
			return true
		}
	}
	return false
}

// normalizedNameLen returns the number of bytes appendNormalizedName writes
// for name. The two functions must agree.
func normalizedNameLen(name string) int {
	// Most member names are plain ASCII with nothing to escape.
	if !needsNormalizedEscape(name) {
		return 4 + len(name) // [' ']
	}
	n := 4 // [' ']
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		switch r {
		case '\b', '\f', '\n', '\r', '\t', '\'', '\\':
			n += 2
		default:
			if r < 0x20 {
				n += 6 // \u00XX
			} else {
				n += size
			}
		}
		i += size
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
	if !needsNormalizedEscape(name) {
		b = append(b, name...)
		return append(b, '\'', ']')
	}
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		switch r {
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
			if r < 0x20 {
				b = append(b, '\\', 'u', '0', '0', hex[r>>4], hex[r&0xF])
			} else {
				b = append(b, name[i:i+size]...)
			}
		}
		i += size
	}
	return append(b, '\'', ']')
}

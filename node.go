package jsonpath

import (
	"encoding/json/jsontext"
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
}

var rootLocation = &location{}

func (l *location) child(name string) *location {
	if l == nil {
		return nil
	}
	return &location{parent: l, name: name, isName: true}
}

func (l *location) elem(i int) *location {
	if l == nil {
		return nil
	}
	return &location{parent: l, index: i}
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
			appendNormalizedName(b[:start], l.name)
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
			appendPointerToken(b[:start], l.name)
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

// writeInt writes the decimal digits of i into dst, which must have exactly
// intLen(i) bytes, without allocating.
func writeInt(dst []byte, i int) {
	for j := len(dst) - 1; j >= 0; j-- {
		dst[j] = byte('0' + i%10)
		i /= 10
	}
}

// normalizedNameLen returns the number of bytes appendNormalizedName writes
// for name. The two functions must agree.
func normalizedNameLen(name string) int {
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

// pointerTokenLen returns the number of bytes appendPointerToken writes for
// name: a leading '/' and the escapes of RFC 6901 Section 3.
func pointerTokenLen(name string) int {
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
// [jsontext.Pointer.AppendToken] does.
func appendPointerToken(b []byte, name string) {
	b = append(b, '/')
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
}

func appendNormalizedName(b []byte, name string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '[', '\'')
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

// NodeList is the result of a query: a list of nodes in RFC 9535 order.
type NodeList []Node

// Values returns the values of the nodes.
func (l NodeList) Values() []*Value {
	vs := make([]*Value, len(l))
	for i, n := range l {
		vs[i] = n.Value
	}
	return vs
}

// NormalizedPaths returns the Normalized Paths of the nodes.
func (l NodeList) NormalizedPaths() []string {
	ps := make([]string, len(l))
	for i, n := range l {
		ps[i] = n.NormalizedPath()
	}
	return ps
}

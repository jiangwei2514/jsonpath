package jsonpath

import (
	"encoding/json/jsontext"
	"strconv"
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

func (l *location) steps() []*location {
	var s []*location
	for ; l != nil && l.parent != nil; l = l.parent {
		s = append(s, l)
	}
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
	return s
}

// NormalizedPath returns the Normalized Path (RFC 9535 Section 2.7) of the
// node, such as $['store']['book'][0]. It returns "" if the location of the
// node is not tracked (nodes passed to function extensions).
func (n Node) NormalizedPath() string {
	if n.loc == nil {
		return ""
	}
	b := []byte{'$'}
	for _, s := range n.loc.steps() {
		if s.isName {
			b = appendNormalizedName(b, s.name)
		} else {
			b = append(b, '[')
			b = strconv.AppendInt(b, int64(s.index), 10)
			b = append(b, ']')
		}
	}
	return string(b)
}

// Pointer returns the location of the node as a JSON Pointer (RFC 6901).
// It returns "" both for the root node and for untracked locations; use
// [Node.NormalizedPath], which returns "$" for the root, to tell them apart.
func (n Node) Pointer() jsontext.Pointer {
	var p jsontext.Pointer
	if n.loc == nil {
		return p
	}
	for _, s := range n.loc.steps() {
		if s.isName {
			p = p.AppendToken(s.name)
		} else {
			p = p.AppendToken(strconv.Itoa(s.index))
		}
	}
	return p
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

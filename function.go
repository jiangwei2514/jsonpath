package jsonpath

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"unicode/utf8"
)

// Type is a type of the JSONPath function extension type system
// (RFC 9535 Section 2.4.1).
type Type uint8

const (
	// ValueType values are JSON values or Nothing. At run time they are
	// represented by *Value, where a nil *Value denotes Nothing.
	ValueType Type = iota + 1
	// LogicalType values are LogicalTrue or LogicalFalse, represented by bool.
	LogicalType
	// NodesType values are nodelists, represented by []Node.
	NodesType
)

// String returns the RFC 9535 name of the type.
func (t Type) String() string {
	switch t {
	case ValueType:
		return "ValueType"
	case LogicalType:
		return "LogicalType"
	case NodesType:
		return "NodesType"
	}
	return fmt.Sprintf("Type(%d)", uint8(t))
}

// FunctionResult is the set of result types supported by [Function]: *Value
// for ValueType, bool for LogicalType and []Node for NodesType. Only these
// types and aliases of them are supported, not user-defined types with the
// same underlying type. It is a type constraint, not a runtime interface.
type FunctionResult interface {
	*Value | bool | []Node
}

// Function is a function extension (RFC 9535 Section 2.4).
//
// T determines the result type: *Value for ValueType, bool for LogicalType or
// []Node for NodesType. Func must be non-nil and implements the function.
// A nil *Value result denotes Nothing and a nil []Node the empty nodelist.
// The statically typed result prevents returning a value of the wrong type.
//
// The implementation receives one argument per entry of Params, read with the
// method of [Args] that matches the declared parameter type.
//
// The implementation must be safe for concurrent use. Evaluation may
// short-circuit, so it must not depend on a fixed number or order of calls.
// The signature has no error return or cancellation channel; a panic in the
// implementation propagates to the caller of the query method.
//
// Args and argument node slices are read-only; copy the []Node slices to
// retain them after the call returns. Referenced Nodes and Values may be
// retained, but Values remain immutable. A returned []Node may reuse an
// argument slice, but must not be modified after return.
type Function[T FunctionResult] struct {
	Name   string
	Params []Type
	Func   func(args Args) T
}

// function is an immutable registered function with a typed implementation.
type function struct {
	Name   string
	Params []Type

	Value   func(args Args) *Value
	Logical func(args Args) bool
	Nodes   func(args Args) []Node
}

// Args holds the arguments of a function extension call, one per parameter.
// Reading an argument with the method that does not match its declared type,
// or with an index out of range, returns the zero value of the result (Nothing,
// LogicalFalse or the empty nodelist) instead of panicking.
type Args struct{ a []any }

// Len returns the number of arguments, which is the number of parameters.
func (a Args) Len() int { return len(a.a) }

// Value returns argument i of a ValueType parameter; nil denotes Nothing.
func (a Args) Value(i int) *Value {
	if uint(i) < uint(len(a.a)) {
		v, _ := a.a[i].(*Value)
		return v
	}
	return nil
}

// Logical returns argument i of a LogicalType parameter.
func (a Args) Logical(i int) bool {
	if uint(i) < uint(len(a.a)) {
		b, _ := a.a[i].(bool)
		return b
	}
	return false
}

// Nodes returns argument i of a NodesType parameter as a read-only slice.
// A nil slice denotes an empty nodelist. Copy the slice to retain it after the
// function call returns; referenced Nodes and immutable Values may be retained.
func (a Args) Nodes(i int) []Node {
	if uint(i) < uint(len(a.a)) {
		l, _ := a.a[i].([]Node)
		return l
	}
	return nil
}

// result returns the result type of f, or 0 if f has no implementation.
func (f *function) result() Type {
	switch {
	case f.Value != nil:
		return ValueType
	case f.Logical != nil:
		return LogicalType
	case f.Nodes != nil:
		return NodesType
	}
	return 0
}

// builtinKind identifies an RFC 9535 built-in function, so that [funcCall] can
// evaluate it without materializing the []any argument list.
type builtinKind uint8

const (
	notBuiltin builtinKind = iota
	builtinLength
	builtinCount
	builtinMatch
	builtinSearch
	builtinValue
)

// builtinKindOf reports how the built-in function of that name is evaluated,
// or notBuiltin if fn is a function extension registered by the user. fn is
// the function the parser found for name, so replacing a built-in function
// with [Parser.Register] turns the specialized evaluation off.
func builtinKindOf(name string, fn *function) builtinKind {
	if builtinFuncs[name] != fn {
		return notBuiltin
	}
	switch name {
	case "length":
		return builtinLength
	case "count":
		return builtinCount
	case "match":
		return builtinMatch
	case "search":
		return builtinSearch
	case "value":
		return builtinValue
	}
	return notBuiltin
}

func (f *Function[T]) compile() (*function, error) {
	if f == nil {
		return nil, errors.New("jsonpath: nil function")
	}
	if !isFunctionName(f.Name) {
		return nil, fmt.Errorf("jsonpath: invalid function name %q", f.Name)
	}
	for _, p := range f.Params {
		if p < ValueType || p > NodesType {
			return nil, fmt.Errorf("jsonpath: function %s: invalid parameter type %v", f.Name, p)
		}
	}
	if f.Func == nil {
		return nil, fmt.Errorf("jsonpath: function %s: Func is nil", f.Name)
	}
	fn := &function{Name: f.Name, Params: f.Params}
	switch impl := any(f.Func).(type) {
	case func(Args) *Value:
		fn.Value = impl
	case func(Args) bool:
		fn.Logical = impl
	case func(Args) []Node:
		fn.Nodes = impl
	}
	return fn, nil
}

// isFunctionName reports whether s matches
// function-name = LCALPHA *( LCALPHA / "_" / DIGIT ).
func isFunctionName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func builtinFunctions() []*function {
	return []*function{
		{
			// length(): RFC 9535 Section 2.4.4.
			Name: "length", Params: []Type{ValueType},
			Value: func(a Args) *Value { return lengthValue(a.Value(0)) },
		},
		{
			// count(): RFC 9535 Section 2.4.5.
			Name: "count", Params: []Type{NodesType},
			Value: func(a Args) *Value { return countValue(a.Nodes(0)) },
		},
		{
			// match(): RFC 9535 Section 2.4.6.
			Name: "match", Params: []Type{ValueType, ValueType},
			Logical: func(a Args) bool { return regexpMatch(a.Value(0), a.Value(1), true) },
		},
		{
			// search(): RFC 9535 Section 2.4.7.
			Name: "search", Params: []Type{ValueType, ValueType},
			Logical: func(a Args) bool { return regexpMatch(a.Value(0), a.Value(1), false) },
		},
		{
			// value(): RFC 9535 Section 2.4.8.
			Name: "value", Params: []Type{NodesType},
			Value: func(a Args) *Value { return soleValue(a.Nodes(0)) },
		},
	}
}

// countValue implements count(): RFC 9535 Section 2.4.5.
func countValue(l []Node) *Value {
	return newInt(int64(len(l)))
}

// soleValue implements value(): RFC 9535 Section 2.4.8.
func soleValue(l []Node) *Value {
	if len(l) == 1 {
		return l[0].Value
	}
	return nil
}

// lengthValue implements length(): RFC 9535 Section 2.4.4.
func lengthValue(v *Value) *Value {
	switch v.Kind() {
	case jsontext.KindString:
		return newInt(int64(utf8.RuneCountInString(v.str())))
	case jsontext.KindBeginArray, jsontext.KindBeginObject:
		return newInt(int64(v.Len()))
	}
	return nil
}

// regexpMatch implements match() (full) and search() (not full): RFC 9535
// Sections 2.4.6 and 2.4.7.
func regexpMatch(s, pat *Value, full bool) bool {
	if s.Kind() != jsontext.KindString || pat.Kind() != jsontext.KindString {
		return false
	}
	re := cachedIRegexp(pat.str(), full)
	return re != nil && re.MatchString(s.str())
}

type regexpKey struct {
	pattern string
	full    bool
}

const regexpCacheSize = 512

var regexpCache struct {
	sync.Mutex
	m map[regexpKey]*regexp.Regexp
}

// cachedIRegexp compiles an I-Regexp, returning nil if it is invalid.
func cachedIRegexp(pattern string, full bool) *regexp.Regexp {
	key := regexpKey{pattern, full}
	regexpCache.Lock()
	re, ok := regexpCache.m[key]
	regexpCache.Unlock()
	if ok {
		return re
	}
	re, err := compileIRegexp(pattern, full)
	if err != nil {
		re = nil
	}
	regexpCache.Lock()
	if regexpCache.m == nil || len(regexpCache.m) >= regexpCacheSize {
		regexpCache.m = make(map[regexpKey]*regexp.Regexp)
	}
	regexpCache.m[key] = re
	regexpCache.Unlock()
	return re
}

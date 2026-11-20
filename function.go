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
	// NodesType values are nodelists, represented by NodeList.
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

// Function is a function extension (RFC 9535 Section 2.4).
//
// Call receives one argument per parameter, represented according to the
// parameter's declared type (*Value, bool or NodeList; a nil *Value denotes
// Nothing), and must return a value represented according to Result. For
// ValueType and NodesType results, an untyped nil is accepted as Nothing and
// as the empty nodelist respectively. Returning a value of another type is a
// programming error and causes a panic with a descriptive message.
//
// Call must be safe for concurrent use. Evaluation may short-circuit, so it
// must not depend on a fixed number or order of calls. The signature has no
// error return or cancellation channel.
//
// args and argument NodeLists are read-only; copy their slices to retain them
// after Call returns. Referenced Nodes and Values may be retained, but Values
// remain immutable. A returned NodeList may reuse an argument slice, but must
// not be modified after return.
type Function struct {
	Name   string
	Params []Type
	Result Type
	Call   func(args []any) any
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
func builtinKindOf(name string, fn *Function) builtinKind {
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

// checkResult validates and normalizes a result returned by f.Call.
func (f *Function) checkResult(r any) any {
	switch f.Result {
	case ValueType:
		switch v := r.(type) {
		case nil:
			return (*Value)(nil)
		case *Value:
			return v
		}
	case LogicalType:
		if b, ok := r.(bool); ok {
			return b
		}
	case NodesType:
		switch l := r.(type) {
		case nil:
			return NodeList(nil)
		case NodeList:
			return l
		}
	}
	panic(fmt.Sprintf("jsonpath: function %s() has result type %v but returned %T", f.Name, f.Result, r))
}

func (f *Function) validate() error {
	if f == nil || f.Call == nil {
		return errors.New("jsonpath: function has no Call implementation")
	}
	if !isFunctionName(f.Name) {
		return fmt.Errorf("jsonpath: invalid function name %q", f.Name)
	}
	for _, p := range f.Params {
		if p < ValueType || p > NodesType {
			return fmt.Errorf("jsonpath: function %s: invalid parameter type %v", f.Name, p)
		}
	}
	if f.Result < ValueType || f.Result > NodesType {
		return fmt.Errorf("jsonpath: function %s: invalid result type %v", f.Name, f.Result)
	}
	return nil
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

func argValue(a any) *Value {
	v, _ := a.(*Value)
	return v
}

func builtinFunctions() []*Function {
	return []*Function{
		{
			// length(): RFC 9535 Section 2.4.4.
			Name: "length", Params: []Type{ValueType}, Result: ValueType,
			Call: func(args []any) any { return lengthValue(argValue(args[0])) },
		},
		{
			// count(): RFC 9535 Section 2.4.5.
			Name: "count", Params: []Type{NodesType}, Result: ValueType,
			Call: func(args []any) any {
				l, _ := args[0].(NodeList)
				return countValue(l)
			},
		},
		{
			// match(): RFC 9535 Section 2.4.6.
			Name: "match", Params: []Type{ValueType, ValueType}, Result: LogicalType,
			Call: func(args []any) any { return regexpMatch(argValue(args[0]), argValue(args[1]), true) },
		},
		{
			// search(): RFC 9535 Section 2.4.7.
			Name: "search", Params: []Type{ValueType, ValueType}, Result: LogicalType,
			Call: func(args []any) any { return regexpMatch(argValue(args[0]), argValue(args[1]), false) },
		},
		{
			// value(): RFC 9535 Section 2.4.8.
			Name: "value", Params: []Type{NodesType}, Result: ValueType,
			Call: func(args []any) any {
				l, _ := args[0].(NodeList)
				return soleValue(l)
			},
		},
	}
}

// countValue implements count(): RFC 9535 Section 2.4.5.
func countValue(l NodeList) *Value {
	return newInt(int64(len(l)))
}

// soleValue implements value(): RFC 9535 Section 2.4.8.
func soleValue(l NodeList) *Value {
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

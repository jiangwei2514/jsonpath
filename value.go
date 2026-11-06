package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
)

// Kind is the kind of a JSON value.
type Kind byte

const (
	KindInvalid Kind = iota
	KindNull
	KindBool
	KindNumber
	KindString
	KindArray
	KindObject
)

// String returns the name of the kind.
func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindBool:
		return "bool"
	case KindNumber:
		return "number"
	case KindString:
		return "string"
	case KindArray:
		return "array"
	case KindObject:
		return "object"
	default:
		return "invalid"
	}
}

// indexThreshold is the number of object members above which a hash index is
// built to speed up name lookups.
const indexThreshold = 8

// Value is an immutable JSON value.
//
// Object members keep their document order and numbers keep their original
// textual representation. A Value must not be modified after construction;
// slices returned by [Value.Elems] and [Value.Members] must be treated as
// read-only.
type Value struct {
	kind    Kind
	b       bool
	s       string // string content, or the literal text of a number
	n       float64
	elems   []*Value
	members []Member
	index   map[string]int
}

// Member is a name/value pair of a JSON object.
type Member struct {
	Name  string
	Value *Value
}

var (
	nullValue  = &Value{kind: KindNull}
	trueValue  = &Value{kind: KindBool, b: true}
	falseValue = &Value{kind: KindBool}
)

// Null returns the JSON null value.
func Null() *Value { return nullValue }

// Bool returns a JSON boolean.
func Bool(b bool) *Value {
	if b {
		return trueValue
	}
	return falseValue
}

// Float returns a JSON number. It panics if f is NaN or an infinity.
func Float(f float64) *Value {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		panic("jsonpath: invalid JSON number " + strconv.FormatFloat(f, 'g', -1, 64))
	}
	return &Value{kind: KindNumber, n: f, s: string(jsontext.AppendFloat(nil, f, 64))}
}

// Int returns a JSON number holding an integer.
func Int(i int64) *Value {
	return &Value{kind: KindNumber, n: float64(i), s: strconv.FormatInt(i, 10)}
}

// numberFromText creates a number from already validated JSON number text.
func numberFromText(text string) *Value {
	f, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		f = math.NaN()
	}
	return &Value{kind: KindNumber, n: f, s: text}
}

// String returns a JSON string.
func String(s string) *Value { return &Value{kind: KindString, s: s} }

// Array returns a JSON array. elems is copied; nil elements become null.
func Array(elems ...*Value) *Value {
	a := make([]*Value, len(elems))
	for i, e := range elems {
		if e == nil {
			e = nullValue
		}
		a[i] = e
	}
	return &Value{kind: KindArray, elems: a}
}

// Object returns a JSON object. members is copied; nil values become null.
// If names are duplicated, lookups return the first matching member.
func Object(members ...Member) *Value {
	ms := make([]Member, len(members))
	for i, m := range members {
		if m.Value == nil {
			m.Value = nullValue
		}
		ms[i] = m
	}
	v := &Value{kind: KindObject, members: ms}
	v.buildIndex()
	return v
}

func (v *Value) buildIndex() {
	if len(v.members) <= indexThreshold {
		return
	}
	v.index = make(map[string]int, len(v.members))
	for i, m := range v.members {
		if _, ok := v.index[m.Name]; !ok {
			v.index[m.Name] = i
		}
	}
}

// Kind returns the kind of v. A nil Value reports KindInvalid.
func (v *Value) Kind() Kind {
	if v == nil {
		return KindInvalid
	}
	return v.kind
}

// Bool returns the boolean value of v, or false if v is not a boolean.
func (v *Value) Bool() bool { return v != nil && v.kind == KindBool && v.b }

// Float returns the numeric value of v, or 0 if v is not a number.
func (v *Value) Float() float64 {
	if v == nil || v.kind != KindNumber {
		return 0
	}
	return v.n
}

// Int64 returns the value of a number that is an integer representable as an
// int64. Integers beyond the float64 precision are read from the original
// text. It reports false for other values.
func (v *Value) Int64() (int64, bool) {
	if v == nil || v.kind != KindNumber {
		return 0, false
	}
	if i, err := strconv.ParseInt(v.s, 10, 64); err == nil {
		return i, true
	}
	if v.n == math.Trunc(v.n) && v.n >= -(1<<63) && v.n < 1<<63 {
		return int64(v.n), true
	}
	return 0, false
}

// Text returns the content of a string, or the literal text of a number.
// It returns "" for other kinds.
func (v *Value) Text() string {
	if v == nil || (v.kind != KindString && v.kind != KindNumber) {
		return ""
	}
	return v.s
}

// Len returns the number of elements of an array or members of an object,
// and 0 for other kinds.
func (v *Value) Len() int {
	if v == nil {
		return 0
	}
	switch v.kind {
	case KindArray:
		return len(v.elems)
	case KindObject:
		return len(v.members)
	}
	return 0
}

// Index returns the i-th element of an array. Negative indexes count from the
// end of the array. It returns nil if v is not an array or i is out of range.
func (v *Value) Index(i int) *Value {
	if v == nil || v.kind != KindArray {
		return nil
	}
	if i < 0 {
		i += len(v.elems)
	}
	if i < 0 || i >= len(v.elems) {
		return nil
	}
	return v.elems[i]
}

// Get returns the value of the object member with the given name, or nil if
// v is not an object or has no such member.
func (v *Value) Get(name string) *Value {
	if v == nil || v.kind != KindObject {
		return nil
	}
	if v.index != nil {
		if i, ok := v.index[name]; ok {
			return v.members[i].Value
		}
		return nil
	}
	for _, m := range v.members {
		if m.Name == name {
			return m.Value
		}
	}
	return nil
}

// Elems returns the elements of an array (read-only).
func (v *Value) Elems() []*Value {
	if v == nil || v.kind != KindArray {
		return nil
	}
	return v.elems
}

// Members returns the members of an object in document order (read-only).
func (v *Value) Members() []Member {
	if v == nil || v.kind != KindObject {
		return nil
	}
	return v.members
}

// Equal reports whether v and o are equal according to RFC 9535
// Section 2.3.5.2.2: numbers compare by value, arrays element-wise and
// objects by their sets of members, regardless of member order. If an object
// has duplicate member names, only the first member with a given name is
// considered, consistent with [Value.Get].
func (v *Value) Equal(o *Value) bool {
	if v == nil || o == nil {
		return v == o
	}
	if v == o {
		return true
	}
	if v.kind != o.kind {
		return false
	}
	switch v.kind {
	case KindNull:
		return true
	case KindBool:
		return v.b == o.b
	case KindNumber:
		return v.n == o.n
	case KindString:
		return v.s == o.s
	case KindArray:
		if len(v.elems) != len(o.elems) {
			return false
		}
		for i := range v.elems {
			if !v.elems[i].Equal(o.elems[i]) {
				return false
			}
		}
		return true
	case KindObject:
		for _, m := range v.members {
			if v.Get(m.Name) != m.Value {
				continue // shadowed duplicate
			}
			if !m.Value.Equal(o.Get(m.Name)) {
				return false
			}
		}
		for _, m := range o.members {
			if v.Get(m.Name) == nil {
				return false
			}
		}
		return true
	}
	return false
}

// Interface converts v into plain Go values: nil, bool, float64, string,
// []any and map[string]any.
func (v *Value) Interface() any {
	if v == nil {
		return nil
	}
	switch v.kind {
	case KindBool:
		return v.b
	case KindNumber:
		return v.n
	case KindString:
		return v.s
	case KindArray:
		a := make([]any, len(v.elems))
		for i, e := range v.elems {
			a[i] = e.Interface()
		}
		return a
	case KindObject:
		m := make(map[string]any, len(v.members))
		for _, mem := range v.members {
			if _, ok := m[mem.Name]; !ok {
				m[mem.Name] = mem.Value.Interface()
			}
		}
		return m
	}
	return nil
}

// String returns the compact JSON encoding of v.
func (v *Value) String() string {
	return string(v.AppendJSON(nil))
}

// AppendJSON appends the compact JSON encoding of v to dst.
// Invalid UTF-8 in strings is replaced by U+FFFD.
func (v *Value) AppendJSON(dst []byte) []byte {
	if v == nil {
		return append(dst, "null"...)
	}
	switch v.kind {
	case KindBool:
		if v.b {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case KindNumber:
		return append(dst, v.s...)
	case KindString:
		dst, _ = jsontext.AppendQuote(dst, v.s)
		return dst
	case KindArray:
		dst = append(dst, '[')
		for i, e := range v.elems {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = e.AppendJSON(dst)
		}
		return append(dst, ']')
	case KindObject:
		dst = append(dst, '{')
		for i, m := range v.members {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, _ = jsontext.AppendQuote(dst, m.Name)
			dst = append(dst, ':')
			dst = m.Value.AppendJSON(dst)
		}
		return append(dst, '}')
	}
	return append(dst, "null"...)
}

// MarshalJSON implements encoding/json.Marshaler.
func (v *Value) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	if err := v.MarshalJSONTo(enc); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// MarshalJSONTo implements encoding/json/v2.MarshalerTo. Like
// [Value.AppendJSON], a nil or zero Value is encoded as null.
func (v *Value) MarshalJSONTo(enc *jsontext.Encoder) error {
	if v == nil {
		return enc.WriteToken(jsontext.Null)
	}
	switch v.kind {
	case KindNull, KindInvalid:
		return enc.WriteToken(jsontext.Null)
	case KindBool:
		return enc.WriteToken(jsontext.Bool(v.b))
	case KindNumber:
		return enc.WriteValue(jsontext.Value(v.s))
	case KindString:
		return enc.WriteToken(jsontext.String(v.s))
	case KindArray:
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		for _, e := range v.elems {
			if err := e.MarshalJSONTo(enc); err != nil {
				return err
			}
		}
		return enc.WriteToken(jsontext.EndArray)
	case KindObject:
		if err := enc.WriteToken(jsontext.BeginObject); err != nil {
			return err
		}
		for _, m := range v.members {
			if err := enc.WriteToken(jsontext.String(m.Name)); err != nil {
				return err
			}
			if err := m.Value.MarshalJSONTo(enc); err != nil {
				return err
			}
		}
		return enc.WriteToken(jsontext.EndObject)
	}
	return fmt.Errorf("jsonpath: cannot marshal value of kind %v", v.kind)
}

// UnmarshalJSON implements encoding/json.Unmarshaler. Since Values are
// immutable, v must be a zero Value, e.g. new(Value).
func (v *Value) UnmarshalJSON(data []byte) error {
	if err := v.checkUnmarshal(); err != nil {
		return err
	}
	x, err := ParseJSON(data)
	if err != nil {
		return err
	}
	*v = *x
	return nil
}

// UnmarshalJSONFrom implements encoding/json/v2.UnmarshalerFrom. Since Values
// are immutable, v must be a zero Value, e.g. new(Value).
func (v *Value) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if err := v.checkUnmarshal(); err != nil {
		return err
	}
	x, err := DecodeValue(dec)
	if err != nil {
		return err
	}
	*v = *x
	return nil
}

// ErrNotZeroValue is returned when unmarshaling into a Value that already
// holds a JSON value. Values may be shared (for example [Null] and [Bool]
// return shared instances, and query results point into the document), so
// they are never modified in place.
var ErrNotZeroValue = errors.New("jsonpath: cannot unmarshal into a non-zero Value")

func (v *Value) checkUnmarshal() error {
	if v.kind != KindInvalid {
		return ErrNotZeroValue
	}
	return nil
}

// ErrTrailingData is returned when a JSON text is followed by anything other
// than whitespace.
var ErrTrailingData = errors.New("jsonpath: unexpected data after top-level JSON value")

// ValueOf converts x into a *Value by encoding it with encoding/json/v2.
// A *Value is returned as is.
func ValueOf(x any) (*Value, error) {
	if v, ok := x.(*Value); ok && v != nil {
		return v, nil
	}
	b, err := json.Marshal(x)
	if err != nil {
		return nil, err
	}
	return ParseJSON(b)
}

// ParseJSON parses a single JSON text. By default, following I-JSON
// (RFC 7493), invalid UTF-8 and duplicate object member names are rejected;
// opts may change this.
func ParseJSON(data []byte, opts ...jsontext.Options) (*Value, error) {
	return ReadJSON(bytes.NewReader(data), opts...)
}

// ReadJSON reads a single JSON text from r, which must contain nothing else
// apart from whitespace; otherwise [ErrTrailingData] is returned.
func ReadJSON(r io.Reader, opts ...jsontext.Options) (*Value, error) {
	dec := jsontext.NewDecoder(r, opts...)
	v, err := DecodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		if err == nil {
			err = ErrTrailingData
		}
		return nil, err
	}
	return v, nil
}

// DecodeValue reads the next JSON value from dec.
func DecodeValue(dec *jsontext.Decoder) (*Value, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	switch tok.Kind() {
	case jsontext.KindNull:
		return nullValue, nil
	case jsontext.KindFalse:
		return falseValue, nil
	case jsontext.KindTrue:
		return trueValue, nil
	case jsontext.KindString:
		return String(tok.String()), nil
	case jsontext.KindNumber:
		return numberFromText(tok.String()), nil
	case jsontext.KindBeginArray:
		var elems []*Value
		for dec.PeekKind() != jsontext.KindEndArray {
			e, err := DecodeValue(dec)
			if err != nil {
				return nil, err
			}
			elems = append(elems, e)
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		if elems == nil {
			elems = []*Value{}
		}
		return &Value{kind: KindArray, elems: elems}, nil
	case jsontext.KindBeginObject:
		var members []Member
		for dec.PeekKind() != jsontext.KindEndObject {
			name, err := dec.ReadToken()
			if err != nil {
				return nil, err
			}
			key := name.String()
			val, err := DecodeValue(dec)
			if err != nil {
				return nil, err
			}
			members = append(members, Member{Name: key, Value: val})
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		v := &Value{kind: KindObject, members: members}
		v.buildIndex()
		return v, nil
	}
	return nil, fmt.Errorf("jsonpath: unexpected JSON token %v", tok.Kind())
}

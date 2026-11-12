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
	"sync/atomic"
	"unicode/utf8"
	"unsafe"
)

// indexThreshold is the number of object members above which a hash index may
// be built to speed up name lookups (see [object.lookupIndex]).
//
// Scanning up to a few dozen members by name is faster than a map lookup: the
// members are contiguous, comparisons usually fail on the length or the first
// byte, while every map lookup hashes the name and touches memory of a
// per-object map. Measured on a parse of 20000 objects, looking up one member
// per object takes 0.7 ms by scanning and 1.4 ms through the index at 9
// members, and the two are even at roughly 30 members, so the index only pays
// off for objects that are noticeably wider than that.
const indexThreshold = 32

// Value is an immutable JSON value.
//
// Object members keep their document order and numbers keep their original
// textual representation. A Value must not be modified after construction;
// slices returned by [Value.Elems] and [Value.Members] must be treated as
// read-only.
type Value struct {
	// Value is a tagged union kept at 24 bytes on 64-bit platforms, since a
	// parsed document holds one Value per JSON value. The meaning of p and l
	// depends on kind:
	//
	//	String:       p, l = bytes and length of the content    (see str)
	//	Number:       p, l = bytes and length of the literal text (see str),
	//	              f = numeric value                           (see num)
	//	BeginArray:   p, l = first element and length            (see arr)
	//	BeginObject:  p = *object                                 (see obj)
	//	Null, False, True, and the zero Value: unused
	//
	// p is an unsafe.Pointer so that the garbage collector keeps the referenced
	// memory alive. It must only be read through the accessors below, and
	// only after checking kind: reading p as the wrong type is memory
	// corruption, not a panic.
	//
	// l is a uint32 declared right after kind so that both share one word;
	// lengths are therefore limited to maxValueLen.
	kind jsontext.Kind
	l    uint32
	p    unsafe.Pointer
	f    float64
}

// maxValueLen is the maximum length in bytes of a string or number text, and
// the maximum number of elements of an array, that a Value can hold. It is a
// variable so that tests can lower it.
var maxValueLen uint64 = math.MaxUint32

// errValueTooLong is returned when decoding a string, number or array longer
// than maxValueLen.
var errValueTooLong = errors.New("jsonpath: JSON string, number or array exceeds 4294967295 bytes or elements")

// fitsLen reports whether n is at most maxValueLen.
func fitsLen(n int) bool { return uint64(n) <= maxValueLen }

// valueLen converts n to the stored length, panicking if it is too large.
// Decoders check fitsLen first and report errValueTooLong instead.
func valueLen(n int) uint32 {
	if !fitsLen(n) {
		panic(errValueTooLong)
	}
	return uint32(n)
}

// str returns the content of a String or the literal text of a Number.
func (v *Value) str() string { return unsafe.String((*byte)(v.p), int(v.l)) }

// num returns the value of a Number.
func (v *Value) num() float64 { return v.f }

// arr returns the elements of an Array. The result has cap == len, so
// appending to it never writes into the shared backing array.
func (v *Value) arr() []*Value { return unsafe.Slice((**Value)(v.p), int(v.l)) }

// obj returns the data of an Object.
func (v *Value) obj() *object { return (*object)(v.p) }

func newString(s string) *Value {
	return &Value{kind: jsontext.KindString, l: valueLen(len(s)), p: unsafe.Pointer(unsafe.StringData(s))}
}

func newNumber(text string, f float64) *Value {
	return &Value{kind: jsontext.KindNumber, l: valueLen(len(text)), p: unsafe.Pointer(unsafe.StringData(text)), f: f}
}

// newArray returns an array Value that takes ownership of elems. A non-nil
// empty elems keeps [Value.Elems] non-nil for empty arrays.
func newArray(elems []*Value) *Value {
	return &Value{kind: jsontext.KindBeginArray, l: valueLen(len(elems)), p: unsafe.Pointer(unsafe.SliceData(elems))}
}

// newObject returns an object Value that takes ownership of members.
func newObject(members []Member) *Value {
	return &Value{kind: jsontext.KindBeginObject, p: unsafe.Pointer(&object{members: members})}
}

// object holds the data of a JSON object.
type object struct {
	members []Member
	// index maps each name to the position of its first member. It is built
	// lazily, see lookupIndex. It is nil until the first lookup, then
	// scannedOnce, then the built index.
	index atomic.Pointer[map[string]int]
}

// scannedOnce marks an object whose members have been scanned once by name.
var scannedOnce = new(map[string]int)

// lookupIndex returns the name index of o, or nil if the lookup should scan
// the members.
//
// Objects with at most indexThreshold members are always scanned. Larger
// objects are scanned on their first lookup and indexed on the second, so that
// objects that are never looked up by name, or only once (the common case for
// a one-shot query on a freshly parsed document), cost no map.
//
// Values may be shared between goroutines. Concurrent callers may build the
// index more than once, but every build has the same content, and atomic
// publication makes a built map safe to read.
func (o *object) lookupIndex() map[string]int {
	if len(o.members) <= indexThreshold {
		return nil
	}
	switch p := o.index.Load(); p {
	case nil:
		o.index.CompareAndSwap(nil, scannedOnce)
		return nil
	case scannedOnce:
		m := make(map[string]int, len(o.members))
		for i, mem := range o.members {
			if _, ok := m[mem.Name]; !ok {
				m[mem.Name] = i
			}
		}
		o.index.Store(&m)
		return m
	default:
		return *p
	}
}

// Member is a name/value pair of a JSON object.
type Member struct {
	Name  string
	Value *Value
}

var (
	nullValue  = &Value{kind: jsontext.KindNull}
	trueValue  = &Value{kind: jsontext.KindTrue}
	falseValue = &Value{kind: jsontext.KindFalse}
)

// emptyArray and emptyObject are the shared values of [] and {}. They must
// never be modified, like every other Value. emptyArrayPayload keeps the
// payload pointer non-nil so that [Value.Elems] of [] returns a non-nil empty
// slice, as for a parsed []; sharing them then saves the allocation of every
// empty container of a document.
var (
	emptyArrayPayload [1]*Value
	emptyArray        = &Value{kind: jsontext.KindBeginArray, p: unsafe.Pointer(&emptyArrayPayload[0])}
	emptyObjectData   object
	emptyObject       = &Value{kind: jsontext.KindBeginObject, p: unsafe.Pointer(&emptyObjectData)}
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

// smallIntMax is the number of non-negative integers returned from a shared
// table by newInt. The results of length() and count() are usually in that
// range, and they are computed once per candidate in filters.
const smallIntMax = 256

// smallInts holds the shared values of newInt for the numbers below smallIntMax.
var smallInts = func() [smallIntMax]*Value {
	var a [smallIntMax]*Value
	for i := range a {
		a[i] = newNumber(strconv.Itoa(i), float64(i))
	}
	return a
}()

// newInt returns a JSON number holding an integer.
func newInt(i int64) *Value {
	if i >= 0 && i < smallIntMax {
		return smallInts[i]
	}
	return newNumber(strconv.FormatInt(i, 10), float64(i))
}

// errNumberOutOfRange is returned when a JSON number is too large for a
// float64. RFC 9535 Section 2.1 requires an implementation to indicate an
// overflow rather than to malfunction silently, and two numbers that both
// became +Inf would compare equal.
var errNumberOutOfRange = errors.New("jsonpath: JSON number out of the range of float64")

// numberValue returns the float64 value of already validated JSON number text,
// and reports whether it is representable: the text must denote a finite
// float64. A number that underflows to zero is representable, since rounding
// to zero is what IEEE 754 arithmetic does.
//
// The check for overflow is inside the error branch: ParseFloat reports
// [strconv.ErrRange] exactly when the result is not a finite float64 or when it
// underflows, so the common case costs nothing.
func numberValue(text string) (float64, bool) {
	if f, ok := parseInt(text); ok {
		return f, true
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		if !errors.Is(err, strconv.ErrRange) {
			return 0, false // unreachable: text has already been validated
		}
		if math.IsInf(f, 0) {
			return 0, false
		}
	}
	return f, true
}

// parseInt returns the value of text as a float64 if it is an integer literal
// of at most 15 digits, which is the common case for numbers in JSON documents
// and avoids the cost of strconv.ParseFloat. Fifteen digits are always exactly
// representable by a float64.
func parseInt(text string) (float64, bool) {
	s := text
	neg := false
	if len(s) > 0 && s[0] == '-' {
		neg = true
		s = s[1:]
	}
	if n := len(s); n == 0 || n > 15 {
		return 0, false
	}
	var u uint64
	for i := 0; i < len(s); i++ {
		c := s[i] - '0'
		if c > 9 {
			return 0, false
		}
		u = u*10 + uint64(c)
	}
	f := float64(u)
	if neg {
		f = -f
	}
	return f, true
}

// numberFromText creates a number from already validated JSON number text. It
// reports false if the text denotes a value outside the range of float64.
func numberFromText(text string) (*Value, bool) {
	f, ok := numberValue(text)
	if !ok {
		return nil, false
	}
	return newNumber(text, f), true
}

// String returns a JSON string. It panics if s is longer than
// [math.MaxUint32] bytes.
func String(s string) *Value { return newString(s) }

// Array returns a JSON array. elems is copied; nil elements become null.
// It panics if there are more than [math.MaxUint32] elements.
func Array(elems ...*Value) *Value {
	if len(elems) == 0 {
		return emptyArray
	}
	a := make([]*Value, len(elems))
	for i, e := range elems {
		if e == nil {
			e = nullValue
		}
		a[i] = e
	}
	return newArray(a)
}

// Object returns a JSON object. members is copied; nil values become null.
// If names are duplicated, lookups return the first matching member.
func Object(members ...Member) *Value {
	if len(members) == 0 {
		return emptyObject
	}
	ms := make([]Member, len(members))
	for i, m := range members {
		if m.Value == nil {
			m.Value = nullValue
		}
		ms[i] = m
	}
	return newObject(ms)
}

// Kind returns the kind of v as a [jsontext.Kind]: [jsontext.KindNull],
// [jsontext.KindFalse], [jsontext.KindTrue], [jsontext.KindNumber],
// [jsontext.KindString], [jsontext.KindBeginArray] or
// [jsontext.KindBeginObject]. A nil Value reports [jsontext.KindInvalid].
func (v *Value) Kind() jsontext.Kind {
	if v == nil {
		return jsontext.KindInvalid
	}
	return v.kind
}

func (v *Value) bool() bool { return v != nil && v.kind == jsontext.KindTrue }

func (v *Value) float() float64 {
	if v == nil || v.kind != jsontext.KindNumber {
		return 0
	}
	return v.num()
}

// Int64 returns the value of a number that is an integer representable as an
// int64. Integers beyond the float64 precision are read from the original
// text. It reports false for other values.
func (v *Value) Int64() (int64, bool) {
	if v == nil || v.kind != jsontext.KindNumber {
		return 0, false
	}
	if i, err := strconv.ParseInt(v.str(), 10, 64); err == nil {
		return i, true
	}
	if f := v.num(); f == math.Trunc(f) && f >= -(1<<63) && f < 1<<63 {
		return int64(f), true
	}
	return 0, false
}

func (v *Value) text() string {
	if v == nil || (v.kind != jsontext.KindString && v.kind != jsontext.KindNumber) {
		return ""
	}
	return v.str()
}

// Len returns the number of elements of an array or members of an object,
// and 0 for other kinds.
func (v *Value) Len() int {
	if v == nil {
		return 0
	}
	switch v.kind {
	case jsontext.KindBeginArray:
		return len(v.arr())
	case jsontext.KindBeginObject:
		return len(v.obj().members)
	}
	return 0
}

// Get returns the value of the object member with the given name, or nil if
// v is not an object or has no such member.
func (v *Value) Get(name string) *Value {
	if v == nil || v.kind != jsontext.KindBeginObject {
		return nil
	}
	o := v.obj()
	if index := o.lookupIndex(); index != nil {
		if i, ok := index[name]; ok {
			return o.members[i].Value
		}
		return nil
	}
	for _, m := range o.members {
		if m.Name == name {
			return m.Value
		}
	}
	return nil
}

// Elems returns the elements of an array (read-only).
func (v *Value) Elems() []*Value {
	if v == nil || v.kind != jsontext.KindBeginArray {
		return nil
	}
	return v.arr()
}

// Members returns the members of an object in document order (read-only).
func (v *Value) Members() []Member {
	if v == nil || v.kind != jsontext.KindBeginObject {
		return nil
	}
	return v.obj().members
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
	case jsontext.KindNull, jsontext.KindFalse, jsontext.KindTrue:
		return true
	case jsontext.KindNumber:
		return v.num() == o.num()
	case jsontext.KindString:
		return v.str() == o.str()
	case jsontext.KindBeginArray:
		a, b := v.arr(), o.arr()
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if !a[i].Equal(b[i]) {
				return false
			}
		}
		return true
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			if v.Get(m.Name) != m.Value {
				continue // shadowed duplicate
			}
			if !m.Value.Equal(o.Get(m.Name)) {
				return false
			}
		}
		for _, m := range o.obj().members {
			if v.Get(m.Name) == nil {
				return false
			}
		}
		return true
	}
	return false
}

// Convertible is the set of types supported by [Value.As].
type Convertible interface {
	bool | string |
		float64 | float32 |
		int | int8 | int16 | int32 | int64 |
		uint | uint8 | uint16 | uint32 | uint64 |
		*Value | []*Value | []Member
}

// As converts v to T. It reports false, returning the zero T, if v does not
// hold a JSON value of the matching kind or the value does not fit in T:
//
//   - bool: true or false
//   - string: a string
//   - float64, float32: a finite number in the range of T; precision may be
//     lost
//   - signed and unsigned integers: an integer number in the range of T; like
//     [Value.Int64], large integers are read from the original text
//   - *Value: any non-nil v
//   - []*Value: the elements of an array (read-only, see [Value.Elems])
//   - []Member: the members of an object (read-only, see [Value.Members])
//
// For example:
//
//	price, ok := v.Get("price").As[float64]()
func (v *Value) As[T Convertible]() (T, bool) {
	var t T
	var ok bool
	switch p := any(&t).(type) {
	case *bool:
		*p, ok = v.bool(), v.Kind() == jsontext.KindTrue || v.Kind() == jsontext.KindFalse
	case *string:
		*p, ok = v.text(), v.Kind() == jsontext.KindString
	case *float64:
		*p = v.float()
		ok = v.Kind() == jsontext.KindNumber && !math.IsInf(*p, 0) && !math.IsNaN(*p)
	case *float32:
		f := v.float()
		*p = float32(f)
		ok = v.Kind() == jsontext.KindNumber && !math.IsNaN(f) && !math.IsInf(float64(*p), 0)
	case *int:
		ok = asSigned(v, p)
	case *int8:
		ok = asSigned(v, p)
	case *int16:
		ok = asSigned(v, p)
	case *int32:
		ok = asSigned(v, p)
	case *int64:
		ok = asSigned(v, p)
	case *uint:
		ok = asUnsigned(v, p)
	case *uint8:
		ok = asUnsigned(v, p)
	case *uint16:
		ok = asUnsigned(v, p)
	case *uint32:
		ok = asUnsigned(v, p)
	case *uint64:
		ok = asUnsigned(v, p)
	case **Value:
		*p, ok = v, v != nil
	case *[]*Value:
		*p, ok = v.Elems(), v.Kind() == jsontext.KindBeginArray
	case *[]Member:
		*p, ok = v.Members(), v.Kind() == jsontext.KindBeginObject
	}
	if !ok {
		var zero T
		return zero, false
	}
	return t, true
}

func asSigned[I int | int8 | int16 | int32 | int64](v *Value, p *I) bool {
	i, ok := v.Int64()
	if !ok || int64(I(i)) != i {
		return false
	}
	*p = I(i)
	return true
}

func asUnsigned[U uint | uint8 | uint16 | uint32 | uint64](v *Value, p *U) bool {
	u, ok := v.uint64()
	if !ok || uint64(U(u)) != u {
		return false
	}
	*p = U(u)
	return true
}

// uint64 is the unsigned counterpart of [Value.Int64].
func (v *Value) uint64() (uint64, bool) {
	if v == nil || v.kind != jsontext.KindNumber {
		return 0, false
	}
	if u, err := strconv.ParseUint(v.str(), 10, 64); err == nil {
		return u, true
	}
	if f := v.num(); f == math.Trunc(f) && f >= 0 && f < 1<<64 {
		return uint64(f), true
	}
	return 0, false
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
	case jsontext.KindTrue:
		return append(dst, "true"...)
	case jsontext.KindFalse:
		return append(dst, "false"...)
	case jsontext.KindNumber:
		return append(dst, v.str()...)
	case jsontext.KindString:
		dst, _ = jsontext.AppendQuote(dst, v.str())
		return dst
	case jsontext.KindBeginArray:
		dst = append(dst, '[')
		for i, e := range v.arr() {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = e.AppendJSON(dst)
		}
		return append(dst, ']')
	case jsontext.KindBeginObject:
		dst = append(dst, '{')
		for i, m := range v.obj().members {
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

// MarshalJSONTo implements encoding/json/v2.MarshalerTo. Like
// [Value.AppendJSON], a nil or zero Value is encoded as null.
func (v *Value) MarshalJSONTo(enc *jsontext.Encoder) error {
	if v == nil {
		return enc.WriteToken(jsontext.Null)
	}
	switch v.kind {
	case jsontext.KindNull, jsontext.KindInvalid:
		return enc.WriteToken(jsontext.Null)
	case jsontext.KindFalse:
		return enc.WriteToken(jsontext.False)
	case jsontext.KindTrue:
		return enc.WriteToken(jsontext.True)
	case jsontext.KindNumber:
		return enc.WriteValue(jsontext.Value(v.str()))
	case jsontext.KindString:
		return enc.WriteToken(jsontext.String(v.str()))
	case jsontext.KindBeginArray:
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		for _, e := range v.arr() {
			if err := e.MarshalJSONTo(enc); err != nil {
				return err
			}
		}
		return enc.WriteToken(jsontext.EndArray)
	case jsontext.KindBeginObject:
		if err := enc.WriteToken(jsontext.BeginObject); err != nil {
			return err
		}
		for _, m := range v.obj().members {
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
	if v.kind != jsontext.KindInvalid {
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
//
// A number outside the range of float64 (such as 1e400) is reported as an
// error: RFC 9535 Section 2.1 requires an indication of overflow, and a number
// silently rounded to +Inf would compare equal to every other such number. A
// number that underflows to zero is accepted, as IEEE 754 arithmetic rounds it.
func ParseJSON(data []byte, opts ...jsontext.Options) (*Value, error) {
	// A *bytes.Buffer lets jsontext decode straight out of data instead of
	// copying it into a growing internal buffer.
	return readJSON(bytes.NewBuffer(data), true, opts)
}

// ReadJSON reads a single JSON text from r, which must contain nothing else
// apart from whitespace; otherwise [ErrTrailingData] is returned. Numbers
// outside the range of float64 are rejected, like [ParseJSON].
func ReadJSON(r io.Reader, opts ...jsontext.Options) (*Value, error) {
	return readJSON(r, false, opts)
}

// readJSON is ReadJSON; buffered reports that r reads from a byte slice, see
// valueDecoder.value.
func readJSON(r io.Reader, buffered bool, opts []jsontext.Options) (*Value, error) {
	dec, checkNames := newDecoder(r, opts)
	v, err := decodeValue(dec, checkNames, buffered)
	if err != nil {
		return nil, err
	}
	if err := expectEOF(dec); err != nil {
		return nil, err
	}
	return v, nil
}

// expectEOF checks that dec has nothing left but whitespace after the value
// it has just read. It returns [ErrTrailingData] if another value follows, and
// the decoder's syntax error for anything else.
func expectEOF(dec *jsontext.Decoder) error {
	if _, err := dec.ReadToken(); err != io.EOF {
		if err == nil {
			err = ErrTrailingData
		}
		return err
	}
	return nil
}

// DecodeValue reads the next JSON value from dec. Numbers outside the range of
// float64 are rejected, like [ParseJSON].
func DecodeValue(dec *jsontext.Decoder) (*Value, error) {
	return decodeValue(dec, false, false)
}

// newDecoder returns a decoder for a single JSON text read from r, and whether
// the value decoder must reject duplicate object member names itself.
//
// jsontext remembers the names of every object it tokenizes in order to
// detect duplicates, which costs about 15% of a parse (measured on a 2.25 MiB
// document of 20000 objects), while matching the names of the decoded
// [Member]s is nearly free: they are already copied out of the token stream,
// and the comparison usually fails on the length. That is only done for the
// default options, since opts may allow duplicate names or otherwise change
// the decoding, in which case the check stays in jsontext.
func newDecoder(r io.Reader, opts []jsontext.Options) (dec *jsontext.Decoder, checkNames bool) {
	if len(opts) == 0 {
		return jsontext.NewDecoder(r, jsontext.AllowDuplicateNames(true)), true
	}
	return jsontext.NewDecoder(r, opts...), false
}

// decodeValue reads a single JSON value from dec, rejecting duplicate object
// member names if checkNames is set; see newDecoder. buffered reports that dec
// reads from a byte slice, see valueDecoder.value.
func decodeValue(dec *jsontext.Decoder, checkNames, buffered bool) (*Value, error) {
	var d valueDecoder
	d.checkNames = checkNames
	d.buffered = buffered
	return d.decode(dec)
}

// maxLeafSlab is the maximum number of Values in a leaf slab.
const maxLeafSlab = 1024

// maxTextSlab is the maximum size in bytes of a text slab. Texts longer than
// a quarter of it get an allocation of their own, so that a slab is neither
// wasted by a large text nor kept alive by one.
const maxTextSlab = 16 << 10

// valueDecoder decodes JSON values with fewer allocations than building every
// Value separately. The zero valueDecoder is ready to use, and may be reused
// for successive values.
//
// The Values of strings and numbers are carved out of shared slabs, whose size
// doubles from 2 up to maxLeafSlab. Keeping any one of them keeps its whole
// slab alive, so only leaves, which refer to no other Value, are put there: a
// kept query result then retains at most one slab of other leaves and their
// text, never other parts of the document. Arrays and objects are never put
// in a shared slab.
//
// The text of strings, numbers and member names is likewise copied into
// shared byte slabs, whose size doubles up to maxTextSlab, instead of being
// allocated string by string. Text holds no pointers, so a kept string
// retains at most its own slab of other text.
//
// Arrays and objects of up to 8 entries are each allocated in one piece with
// their entries, see arrayBlock.
//
// The elements and members of the containers being decoded are collected on
// shared stacks, so that each container's slice is allocated once with its
// exact length instead of being grown by appending. Popped entries are
// cleared so that a reused decoder does not keep earlier values alive.
type valueDecoder struct {
	// checkNames reports that duplicate object member names must be rejected
	// here, because the decoder was created with jsontext's check turned off;
	// see newDecoder.
	checkNames bool
	// buffered reports that the decoder reads from a byte slice, so that a
	// value can be read as text without holding it in memory twice, see
	// value.
	buffered bool
	leaves   []Value // unused part of the current leaf slab
	slab     int     // size of the current leaf slab
	text     []byte  // unused part of the current text slab
	textSlab int     // size of the current text slab
	unquoted []byte  // scratch buffer of unquote
	elems    []*Value
	members  []Member
}

// decode reads the next JSON value from dec. Values from different calls
// never share a slab, so keeping one of them does not keep the others alive.
func (d *valueDecoder) decode(dec *jsontext.Decoder) (*Value, error) {
	d.reset()
	return d.value(dec)
}

// decodeText is like decode for raw, text that a decoder has already
// validated, with the options of the stream it was read from.
func (d *valueDecoder) decodeText(raw []byte) (*Value, error) {
	d.reset()
	v, _, err := d.rawValue(raw, 0)
	return v, err
}

func (d *valueDecoder) reset() {
	d.leaves, d.slab = nil, 0
	d.text, d.textSlab = nil, 0
	clear(d.elems)
	clear(d.members)
	d.elems, d.members = d.elems[:0], d.members[:0]
}

// decodeShared is like decode but keeps using the current leaf slab, like
// decodeObject. It is meant for streams of small values that are decoded one
// at a time, such as the elements of an array kept in a window: restarting the
// slab for each of them would allocate almost every leaf on its own. A kept
// result can therefore retain one slab of other leaves.
func (d *valueDecoder) decodeShared(dec *jsontext.Decoder) (*Value, error) {
	return d.value(dec)
}

func (d *valueDecoder) leaf() *Value {
	if len(d.leaves) == 0 {
		d.slab = min(max(2*d.slab, 2), maxLeafSlab)
		d.leaves = make([]Value, d.slab)
	}
	v := &d.leaves[0]
	d.leaves = d.leaves[1:]
	return v
}

// value reads the next JSON value from dec.
//
// With a buffered decoder, the value is read as text with ReadValue, which
// validates it with a byte scan and aliases the input, and is then decoded
// from that text by rawValue without any further check. That is faster than
// reading it token by token: the bookkeeping of every token costs more than
// the scan, and every string token is copied into a string of its own. On a
// stream, ReadValue would have to hold the whole value in memory on top of
// the decoded one, so it is read token by token instead.
func (d *valueDecoder) value(dec *jsontext.Decoder) (*Value, error) {
	if !d.buffered {
		return d.token(dec)
	}
	raw, err := dec.ReadValue()
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	v, _, err := d.rawValue(raw, 0)
	return v, err
}

// token is value for a decoder that is not buffered: it reads the next JSON
// value from dec token by token.
func (d *valueDecoder) token(dec *jsontext.Decoder) (*Value, error) {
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
	case jsontext.KindString, jsontext.KindNumber:
		// Like leafText, written out since this is the hot path of every
		// decode and leafText is not inlined.
		s := tok.String()
		if !fitsLen(len(s)) {
			return nil, errValueTooLong
		}
		v := d.leaf()
		*v = Value{kind: tok.Kind(), l: uint32(len(s)), p: unsafe.Pointer(unsafe.StringData(s))}
		if v.kind == jsontext.KindNumber {
			f, ok := numberValue(s)
			if !ok {
				return nil, errNumberOutOfRange
			}
			v.f = f
		}
		return v, nil
	case jsontext.KindBeginArray:
		start := len(d.elems)
		for dec.PeekKind() != jsontext.KindEndArray {
			if !fitsLen(len(d.elems) - start + 1) {
				return nil, errValueTooLong
			}
			e, err := d.token(dec)
			if err != nil {
				return nil, err
			}
			d.elems = append(d.elems, e)
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		return d.popArray(start), nil
	case jsontext.KindBeginObject:
		start := len(d.members)
		var names map[string]struct{} // built past dupNameThreshold, see duplicateName
		for dec.PeekKind() != jsontext.KindEndObject {
			name, err := dec.ReadToken()
			if err != nil {
				return nil, err
			}
			key := name.String()
			if d.checkNames && d.duplicateName(start, key, &names) {
				return nil, duplicateNameError(key)
			}
			val, err := d.token(dec)
			if err != nil {
				return nil, err
			}
			d.members = append(d.members, Member{Name: key, Value: val})
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		return d.popObject(start), nil
	}
	return nil, fmt.Errorf("jsonpath: unexpected JSON token %v", tok.Kind())
}

// rawValue decodes the JSON value that starts at b[i], and returns it together
// with the index right after it. b is text that a jsontext.Decoder has already
// validated, so it is scanned without any check; the result is the value that
// reading it token by token would give, with the decoder's options. The text
// of the value is copied, so b may be reused afterwards.
func (d *valueDecoder) rawValue(b []byte, i int) (*Value, int, error) {
	switch b[i] {
	case 'n':
		return nullValue, i + len("null"), nil
	case 't':
		return trueValue, i + len("true"), nil
	case 'f':
		return falseValue, i + len("false"), nil
	case '"':
		end, esc := rawStringEnd(b, i)
		v, err := d.leafText(jsontext.KindString, d.unquote(b[i:end], esc))
		return v, end, err
	case '[':
		start := len(d.elems)
		for i = rawSpace(b, i+1); b[i] != ']'; i = rawNext(b, i) {
			if !fitsLen(len(d.elems) - start + 1) {
				return nil, 0, errValueTooLong
			}
			e, end, err := d.rawValue(b, i)
			if err != nil {
				return nil, 0, err
			}
			d.elems = append(d.elems, e)
			i = end
		}
		return d.popArray(start), i + 1, nil
	case '{':
		return d.rawObject(b, i, nil)
	}
	end := rawNumberEnd(b, i)
	v, err := d.leafText(jsontext.KindNumber, b[i:end])
	return v, end, err
}

// rawObject is rawValue for the object that starts at b[i]. If names is not
// nil, only the members named in it are decoded, like decodeObject does, and
// the others are skipped by bytes.
func (d *valueDecoder) rawObject(b []byte, i int, names map[string]struct{}) (*Value, int, error) {
	start := len(d.members)
	var seen map[string]struct{} // built past dupNameThreshold, see duplicateName
	for i = rawSpace(b, i+1); b[i] != '}'; i = rawNext(b, i) {
		nameEnd, esc := rawStringEnd(b, i)
		name := d.unquote(b[i:nameEnd], esc)
		i = rawSpace(b, rawSpace(b, nameEnd)+1) // past the colon
		// The name is looked up without being made a string first.
		if _, keep := names[string(name)]; names != nil && !keep {
			i = rawValueEnd(b, i)
			continue
		}
		key := d.textOf(name)
		if d.checkNames && d.duplicateName(start, key, &seen) {
			return nil, 0, duplicateNameError(key)
		}
		v, end, err := d.rawValue(b, i)
		if err != nil {
			return nil, 0, err
		}
		d.members = append(d.members, Member{Name: key, Value: v})
		i = end
	}
	return d.popObject(start), i + 1, nil
}

// unquote returns the content of q, the text of a validated JSON string, for
// which rawStringEnd reported esc. Only a string with an escape sequence or
// invalid UTF-8 (when the decoder allows it) needs to be unquoted, like
// jsontext does when reading it. The result is valid until the next call.
func (d *valueDecoder) unquote(q []byte, esc bool) []byte {
	body := q[1 : len(q)-1]
	if !esc || (bytes.IndexByte(body, '\\') < 0 && utf8.Valid(body)) {
		return body
	}
	d.unquoted, _ = jsontext.AppendUnquote(d.unquoted[:0], q)
	return d.unquoted
}

// textOf returns a copy of b as a string, carved out of the text slabs.
func (d *valueDecoder) textOf(b []byte) string {
	n := len(b)
	if n == 0 {
		return ""
	}
	if n > len(d.text) {
		if n > maxTextSlab/4 {
			return string(b)
		}
		d.textSlab = min(max(2*d.textSlab, 64), maxTextSlab)
		d.text = make([]byte, max(d.textSlab, n))
	}
	copy(d.text, b)
	s := unsafe.String(&d.text[0], n)
	d.text = d.text[n:]
	return s
}

// leafText returns a string or number, of the given kind, whose content or
// literal text is b, which must be valid number text for a number. The text
// is copied.
func (d *valueDecoder) leafText(kind jsontext.Kind, b []byte) (*Value, error) {
	if !fitsLen(len(b)) {
		return nil, errValueTooLong
	}
	s := d.textOf(b)
	v := d.leaf()
	*v = Value{kind: kind, l: uint32(len(s)), p: unsafe.Pointer(unsafe.StringData(s))}
	if kind == jsontext.KindNumber {
		f, ok := numberValue(s)
		if !ok {
			return nil, errNumberOutOfRange
		}
		v.f = f
	}
	return v, nil
}

// popArray returns the array of the elements collected on d.elems from index
// start on, and pops them.
func (d *valueDecoder) popArray(start int) *Value {
	var v *Value
	switch elems := d.elems[start:]; len(elems) {
	case 0:
		return emptyArray
	case 1:
		v = blockArray[[1]*Value](elems)
	case 2:
		v = blockArray[[2]*Value](elems)
	case 3:
		v = blockArray[[3]*Value](elems)
	case 4:
		v = blockArray[[4]*Value](elems)
	case 5, 6:
		v = blockArray[[6]*Value](elems)
	case 7, 8:
		v = blockArray[[8]*Value](elems)
	default:
		v = newArray(append(make([]*Value, 0, len(elems)), elems...))
	}
	clear(d.elems[start:])
	d.elems = d.elems[:start]
	return v
}

// popObject is like popArray for the members collected on d.members.
func (d *valueDecoder) popObject(start int) *Value {
	var v *Value
	switch members := d.members[start:]; len(members) {
	case 0:
		return emptyObject
	case 1:
		v = blockObject[[1]Member](members)
	case 2:
		v = blockObject[[2]Member](members)
	case 3:
		v = blockObject[[3]Member](members)
	case 4:
		v = blockObject[[4]Member](members)
	case 5, 6:
		v = blockObject[[6]Member](members)
	case 7, 8:
		v = blockObject[[8]Member](members)
	default:
		v = newObject(append(make([]Member, 0, len(members)), members...))
	}
	clear(d.members[start:])
	d.members = d.members[:start]
	return v
}

// arrayBlock is an array Value allocated together with its elements, whose
// backing array A holds up to a few of them, and objectBlock is an object
// Value allocated together with its data and members. Most containers of a
// document are small, and allocating each of them in one piece instead of two
// or three saves the allocations and lets the garbage collector scan one
// object instead of several. A block only holds its own container, so keeping
// the container keeps nothing else alive.
type (
	arrayBlock[A any] struct {
		v Value
		e A
	}
	objectBlock[A any] struct {
		v Value
		o object
		m A
	}
)

// blockArray returns an array Value of a copy of elems, which must fit in A.
func blockArray[A any](elems []*Value) *Value {
	b := new(arrayBlock[A])
	e := unsafe.Slice((**Value)(unsafe.Pointer(&b.e)), len(elems))
	copy(e, elems)
	b.v = Value{kind: jsontext.KindBeginArray, l: uint32(len(e)), p: unsafe.Pointer(unsafe.SliceData(e))}
	return &b.v
}

// blockObject returns an object Value of a copy of members, which must fit in
// A.
func blockObject[A any](members []Member) *Value {
	b := new(objectBlock[A])
	m := unsafe.Slice((*Member)(unsafe.Pointer(&b.m)), len(members))
	copy(m, members)
	b.o.members = m
	b.v = Value{kind: jsontext.KindBeginObject, p: unsafe.Pointer(&b.o)}
	return &b.v
}

// dupNameThreshold is the number of members of the object being decoded from
// which duplicate names are looked up in a map instead of by scanning the names
// decoded so far. Below it a scan is cheaper, since a comparison usually fails
// on the length or the first byte, and this is roughly where jsontext switches
// from scanning its concatenated names to a map too.
const dupNameThreshold = 64

// duplicateName reports whether key is already the name of a member of the
// object being decoded, whose members start at index start, and otherwise
// records it in *names, which holds the names of the object once it grows past
// dupNameThreshold.
func (d *valueDecoder) duplicateName(start int, key string, names *map[string]struct{}) bool {
	if *names == nil {
		n := len(d.members) - start
		if n < dupNameThreshold {
			for _, m := range d.members[start:] {
				if m.Name == key {
					return true
				}
			}
			return false
		}
		m := make(map[string]struct{}, 2*n)
		for _, mem := range d.members[start:] {
			m[mem.Name] = struct{}{}
		}
		*names = m
	}
	if _, ok := (*names)[key]; ok {
		return true
	}
	(*names)[key] = struct{}{}
	return false
}

// duplicateNameError reports a duplicate object member name found by
// [valueDecoder]. It wraps [jsontext.ErrDuplicateName] like jsontext does, but
// the JSON pointer only holds the name: unlike jsontext, valueDecoder does not
// track the path of the enclosing object, so for a nested object the message
// lacks the "within" part.
func duplicateNameError(name string) error {
	return &jsontext.SyntacticError{
		JSONPointer: jsontext.Pointer("").AppendToken(name),
		Err:         jsontext.ErrDuplicateName,
	}
}

// decodeObject reads the next JSON value from dec as an object, keeping only the
// members named in names. The other members are skipped without being
// materialized, which is what makes streaming a filter over a large document
// worthwhile: a candidate that is not selected never pays for members that
// neither the filter nor the remaining segments look at.
//
// Kept members are complete values, so lookups inside them behave exactly as on
// a fully decoded object, and the reduced member list keeps document order, so
// [Value.Get] and [Value.Members] stay consistent with each other.
//
// Unlike [valueDecoder.decode], this keeps using the current leaf slab across
// calls, so successive filter candidates share slabs instead of restarting the
// doubling every time. A kept result can therefore retain one slab of other
// leaves, which is the same tradeoff a whole-document parse makes.
//
// With a buffered decoder, the object is read as text and decoded by
// rawObject, see value. On a stream, reading it as text would hold the
// skipped members in memory, so they are skipped token by token instead, and
// only the names are read as text, so that the names of skipped members are
// never copied.
func (d *valueDecoder) decodeObject(dec *jsontext.Decoder, names map[string]struct{}, buffered bool) (*Value, error) {
	if buffered {
		raw, err := dec.ReadValue()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		v, _, err := d.rawObject(raw, 0, names)
		return v, err
	}
	if _, err := dec.ReadToken(); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	start := len(d.members)
	for dec.PeekKind() != jsontext.KindEndObject {
		q, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		name := d.unquote(q, true)
		if _, keep := names[string(name)]; !keep {
			if err := dec.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		key := d.textOf(name)
		val, err := d.value(dec)
		if err != nil {
			return nil, err
		}
		d.members = append(d.members, Member{Name: key, Value: val})
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	return d.popObject(start), nil
}

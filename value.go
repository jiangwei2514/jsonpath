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
	"strings"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"
)

// indexThreshold is the number of object members above which a hash index may
// be built to speed up name lookups (see [Value.lookupIndex]).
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
// read-only. Values may be shared by queries and constructors.
//
// The zero Value has kind [jsontext.KindInvalid], not JSON null. It is intended
// as an unmarshaling destination, not as a query root or a child in a JSON tree.
// A nil *Value also has Invalid kind and represents a missing query value;
// use [Null] for JSON null. Encoding a nil or zero Value produces null.
type Value struct {
	// Value is a tagged union kept at 24 bytes on 64-bit platforms, since a
	// parsed document holds one Value per JSON value. The meaning of p and l
	// depends on kind:
	//
	//	String:       p, l = bytes and length of the content    (see str)
	//	Number:       p, l = bytes and length of the literal text (see str),
	//	              f = numeric value                           (see num)
	//	BeginArray:   p, l = first element and length            (see arr)
	//	BeginObject:  p, l = first member and length             (see members,
	//	              index)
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
// the maximum number of elements of an array or members of an object, that a
// Value can hold. It is a variable so that tests can lower it.
var maxValueLen uint64 = math.MaxUint32

// errValueTooLong is returned when decoding a string, number, array or object
// longer than maxValueLen.
var errValueTooLong = errors.New("jsonpath: JSON string, number, array or object exceeds 4294967295 bytes, elements or members")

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

// members returns the members of an Object. The result has cap == len, like
// arr, and is nil for an empty object.
func (v *Value) members() []Member { return unsafe.Slice((*Member)(v.p), int(v.l)) }

// index returns the slot of the name index of an Object with more than
// indexThreshold members, see lookupIndex. Only such objects have one: it is
// the Value field of an unused Member right before the first one (see
// newObject), so it is a pointer word that the garbage collector scans, in the
// allocation of the members. Smaller objects need no index, and therefore
// carry no header at all, which matters since most objects are small.
func (v *Value) index() *atomic.Pointer[map[string]int] {
	return (*atomic.Pointer[map[string]int])(unsafe.Add(v.p, -indexSlotOffset))
}

// indexSlotOffset is the distance from the first member of a wide object back
// to its index slot.
const indexSlotOffset = int(unsafe.Sizeof(Member{}) - unsafe.Offsetof(Member{}.Value))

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

// newObject returns an object Value of n members, which must be at least 1,
// together with its members for the caller to fill in before the Value is
// used. Objects with more than indexThreshold members get the slot of their
// name index right before their members, see Value.index.
func newObject(n int) (*Value, []Member) {
	var ms []Member
	if n > indexThreshold {
		ms = make([]Member, n+1)[1:]
	} else {
		ms = make([]Member, n)
	}
	return &Value{kind: jsontext.KindBeginObject, l: valueLen(n), p: unsafe.Pointer(unsafe.SliceData(ms))}, ms
}

// scannedOnce marks an object whose members have been scanned once by name.
var scannedOnce = new(map[string]int)

// lookupIndex returns the name index of an Object, which maps each name to
// the position of its first member, or nil if the lookup should scan the
// members.
//
// Objects with at most indexThreshold members are always scanned. Larger
// objects are scanned on their first lookup and indexed on the second, so that
// objects that are never looked up by name, or only once (the common case for
// a one-shot query on a freshly parsed document), cost no map. The index slot
// is nil until the first lookup, then scannedOnce, then the built index.
//
// Values may be shared between goroutines. Concurrent callers may build the
// index more than once, but every build has the same content, and atomic
// publication makes a built map safe to read.
func (v *Value) lookupIndex() map[string]int {
	if v.l <= indexThreshold {
		return nil
	}
	index := v.index()
	switch p := index.Load(); p {
	case nil:
		index.CompareAndSwap(nil, scannedOnce)
		return nil
	case scannedOnce:
		m := firstNamePos(v.members())
		index.Store(&m)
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
// slice, as for a parsed []; [Value.Members] of {} is nil. Sharing them saves
// the allocation of every empty container of a document.
var (
	emptyArrayPayload [1]*Value
	emptyArray        = &Value{kind: jsontext.KindBeginArray, p: unsafe.Pointer(&emptyArrayPayload[0])}
	emptyObject       = &Value{kind: jsontext.KindBeginObject}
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

// ErrNumberOutOfRange is returned when a JSON number is outside the range of
// float64, such as 1e400, by the functions that decode JSON and by [Number].
// It may be wrapped; use [errors.Is] to test for it. RFC 9535 Section 2.1
// requires an implementation to indicate an overflow rather than to
// malfunction silently, and two numbers that both became +Inf would compare
// equal. A number that underflows to zero is not an error.
var ErrNumberOutOfRange = errors.New("jsonpath: JSON number out of the range of float64")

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

// Int returns a JSON number holding i, written in decimal. [Value.As]
// converts it back to i exactly, but comparisons and [Value.Equal] use its
// float64 value, which rounds integers beyond 2^53.
func Int(i int64) *Value { return newInt(i) }

// Uint is like [Int] for an unsigned integer.
func Uint(u uint64) *Value {
	if u < smallIntMax {
		return smallInts[u]
	}
	return newNumber(strconv.FormatUint(u, 10), float64(u))
}

// Float returns a JSON number holding f, written as the shortest text that
// reads back as f, in the format of encoding/json. It panics if f is NaN or
// an infinity, which JSON cannot represent.
func Float(f float64) *Value {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		panic(fmt.Sprintf("jsonpath: Float(%v): not a JSON number", f))
	}
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	b := strconv.AppendFloat(make([]byte, 0, 24), f, format, -1, 64)
	if format == 'e' {
		// Shorten an exponent such as e-07 to e-7.
		if n := len(b); n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return newNumber(string(b), f)
}

// Number returns a JSON number whose text is text, which must be a JSON
// number (RFC 8259 Section 6) without surrounding whitespace. The text is
// kept as is, like the numbers of a parsed document, so that [Value.As] and
// encoding see it unchanged. Number returns [ErrNumberOutOfRange] if the
// number is outside the range of float64, and an error if text is not a JSON
// number.
func Number(text string) (*Value, error) {
	if !isJSONNumber(text) {
		return nil, fmt.Errorf("jsonpath: invalid JSON number %q", text)
	}
	if !fitsLen(len(text)) {
		return nil, errValueTooLong
	}
	v, ok := numberFromText(text)
	if !ok {
		return nil, ErrNumberOutOfRange
	}
	return v, nil
}

// isJSONNumber reports whether s is a JSON number:
//
//	number = [ "-" ] ( "0" / digit1-9 *DIGIT ) [ "." 1*DIGIT ] [ ( "e" / "E" ) [ "-" / "+" ] 1*DIGIT ]
func isJSONNumber(s string) bool {
	i := 0
	digits := func() int {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i - start
	}
	if i < len(s) && s[i] == '-' {
		i++
	}
	if i < len(s) && s[i] == '0' {
		i++
	} else if digits() == 0 {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if digits() == 0 {
			return false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if digits() == 0 {
			return false
		}
	}
	return i == len(s)
}

// String returns a JSON string. Each byte of s that is not part of valid
// UTF-8 is replaced by U+FFFD, as decoding with
// [jsontext.AllowInvalidUTF8] does. It panics if the result is longer than
// [math.MaxUint32] bytes.
func String(s string) *Value { return newString(toValidUTF8(s)) }

// toValidUTF8 returns s with each byte that is not part of a valid UTF-8
// sequence replaced by U+FFFD, like jsontext replaces invalid UTF-8 in a
// string it decodes. Unlike [strings.ToValidUTF8], a run of invalid bytes
// becomes one U+FFFD per byte. A valid s is returned as it is.
func toValidUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	b := make([]byte, 0, len(s)+2*utf8.UTFMax)
	for _, r := range s {
		b = utf8.AppendRune(b, r)
	}
	return string(b)
}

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
// Like [String], each byte of a member name that is not part of valid UTF-8
// is replaced by U+FFFD; names are not otherwise normalized. It panics if
// there are more than [math.MaxUint32] members.
// If names are duplicated, lookups return the first matching member.
func Object(members ...Member) *Value {
	if len(members) == 0 {
		return emptyObject
	}
	v, ms := newObject(len(members))
	for i, m := range members {
		m.Name = toValidUTF8(m.Name)
		if m.Value == nil {
			m.Value = nullValue
		}
		ms[i] = m
	}
	return v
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

// int64 returns the exact value of an integer number representable as an
// int64, reading the original text even for decimal and exponent notation.
// It reports false for other values.
func (v *Value) int64() (int64, bool) {
	if v == nil || v.kind != jsontext.KindNumber {
		return 0, false
	}
	s := v.str()
	neg := s[0] == '-'
	limit := uint64(math.MaxInt64)
	if neg {
		s = s[1:]
		limit++
	}
	u, ok := integerMagnitude(s, limit)
	if !ok {
		return 0, false
	}
	if neg {
		return -int64(u), true
	}
	return int64(u), true
}

func (v *Value) text() string {
	if v == nil || (v.kind != jsontext.KindString && v.kind != jsontext.KindNumber) {
		return ""
	}
	return v.str()
}

// Len returns the number of elements of an array or members of an object,
// including members with duplicate names. It returns 0 for nil and other kinds,
// including strings.
func (v *Value) Len() int {
	if v == nil {
		return 0
	}
	switch v.kind {
	case jsontext.KindBeginArray, jsontext.KindBeginObject:
		return int(v.l)
	}
	return 0
}

// Get returns the value of the object member with the given name, or nil if
// v is not an object or has no such member.
func (v *Value) Get(name string) *Value {
	if v == nil || v.kind != jsontext.KindBeginObject {
		return nil
	}
	members := v.members()
	if index := v.lookupIndex(); index != nil {
		if i, ok := index[name]; ok {
			return members[i].Value
		}
		return nil
	}
	for _, m := range members {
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
	return v.members()
}

// Equal reports whether v and o are equal according to RFC 9535
// Section 2.3.5.2.2: numbers compare by value, arrays element-wise and
// objects by their sets of members, regardless of member order. If an object
// has duplicate member names, only the first member with a given name is
// considered, consistent with [Value.Get]. Numbers are compared as float64,
// so distinct number texts can compare equal after rounding. Exact integer
// conversion by [Value.As] does not change this comparison model.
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
		return v.equalObject(o)
	}
	return false
}

// equalObject implements the object case of Equal: equal sets of member names,
// where only the first member with a name counts, as [Value.Get] returns it.
//
// Objects of at most indexThreshold members are compared by scanning, like Get.
// Two wider objects are compared through their name indexes. When only one side
// is wide, the narrow side is walked and its names are looked up in the index of
// the wide one, so neither side is scanned once per member of the other.
//
// The indexes are the ones Get shares (see lookupIndex), so repeated
// comparisons on a shared document reuse them like repeated lookups do. A
// comparison of an object not seen before builds a temporary index that is
// discarded when it ends, so a one-shot or streaming comparison (fresh
// candidates each time) leaves no persistent index behind; a second comparison
// of the same object promotes it to the object's slot.
func (v *Value) equalObject(o *Value) bool {
	a, b := v.members(), o.members()
	am, bm := v.equalIndex(a), o.equalIndex(b)
	if am != nil && bm != nil {
		if len(am) != len(bm) {
			return false // different sets of names
		}
		for name, ai := range am {
			bi, ok := bm[name]
			if !ok || !a[ai].Value.Equal(b[bi].Value) {
				return false
			}
		}
		return true
	}
	// At least one side is narrow: walk the narrower one, look each of its names
	// up in the other (through its index, if it has one), and require both sides
	// to hold as many distinct names.
	narrow, wide, wideIdx := a, b, bm
	if len(b) < len(a) {
		narrow, wide, wideIdx = b, a, am
	}
	distinct := 0
	for i, m := range narrow {
		if firstMemberPos(narrow, m.Name) != i {
			continue // shadowed duplicate
		}
		distinct++
		if ov, ok := findMember(wide, wideIdx, m.Name); !ok || !m.Value.Equal(ov) {
			return false
		}
	}
	if wideIdx != nil {
		return len(wideIdx) == distinct
	}
	return distinctMembers(wide) == distinct
}

// equalIndex returns the first-member name index of v, whose members are ms, or
// nil if ms is too narrow for one (see indexThreshold).
//
// The index is the one Get builds (see lookupIndex), so the two warm the same
// slot. Marking the slot as scanned on the first comparison makes the second one
// build the index Get would build then too. Concurrent callers may build it more
// than once, but every build has the same content and atomic publication makes
// a built map safe to read.
func (v *Value) equalIndex(ms []Member) map[string]int {
	if len(ms) <= indexThreshold {
		return nil
	}
	index := v.index()
	switch p := index.Load(); p {
	case nil:
		index.CompareAndSwap(nil, scannedOnce)
		return firstNamePos(ms)
	case scannedOnce:
		m := firstNamePos(ms)
		index.Store(&m)
		return m
	default:
		return *p
	}
}

// firstNamePos maps each member name of ms to the position of its first member.
// It builds both the index of Get (see lookupIndex) and the temporary one of
// Equal (see equalIndex).
func firstNamePos(ms []Member) map[string]int {
	m := make(map[string]int, len(ms))
	for i, mem := range ms {
		if _, ok := m[mem.Name]; !ok {
			m[mem.Name] = i
		}
	}
	return m
}

// firstMember returns the value of the first member of ms named name, or nil.
func firstMember(ms []Member, name string) *Value {
	for _, m := range ms {
		if m.Name == name {
			return m.Value
		}
	}
	return nil
}

// firstMemberPos returns the position of the first member of ms named name, or
// -1 if there is none. Duplicates are told apart by position, not by value,
// since distinct members may share a value.
func firstMemberPos(ms []Member, name string) int {
	for i, m := range ms {
		if m.Name == name {
			return i
		}
	}
	return -1
}

// findMember returns the value of the first member of ms named name, and whether
// ms has such a member. idx is the first-member name index of ms (see
// equalIndex), or nil to scan the members.
func findMember(ms []Member, idx map[string]int, name string) (*Value, bool) {
	if idx != nil {
		if i, ok := idx[name]; ok {
			return ms[i].Value, true
		}
		return nil, false
	}
	for _, m := range ms {
		if m.Name == name {
			return m.Value, true
		}
	}
	return nil, false
}

// distinctMembers returns the number of distinct member names of ms, counting
// only the first member with each name.
func distinctMembers(ms []Member) int {
	n := 0
	for i, m := range ms {
		if firstMemberPos(ms, m.Name) == i {
			n++
		}
	}
	return n
}

// Convertible is the set of scalar types supported by [Value.As].
// Only the listed built-in types and aliases of them are supported, not
// user-defined types with the same underlying type. It is a type constraint,
// not an interface that can hold runtime values.
type Convertible interface {
	bool | string |
		float64 | float32 |
		int | int8 | int16 | int32 | int64 |
		uint | uint8 | uint16 | uint32 | uint64
}

// As converts a scalar JSON value to T. It reports false, returning the zero T,
// if v does not hold a JSON value of the matching kind or the value does not fit
// in T:
//
//   - bool: true or false
//   - string: a string
//   - float64, float32: a finite number in the range of T; precision may be
//     lost
//   - signed and unsigned integers: an exact integer number in the range of T;
//     decimal and exponent notation are supported without precision loss
//
// Null, arrays, objects, and nil or zero Values cannot be converted.
// Use [Value.Elems] and [Value.Members] to access arrays and objects.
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
	}
	if !ok {
		var zero T
		return zero, false
	}
	return t, true
}

func asSigned[I int | int8 | int16 | int32 | int64](v *Value, p *I) bool {
	i, ok := v.int64()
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

// uint64 is the unsigned counterpart of [Value.int64].
func (v *Value) uint64() (uint64, bool) {
	if v == nil || v.kind != jsontext.KindNumber {
		return 0, false
	}
	s := v.str()
	neg := s[0] == '-'
	if neg {
		s = s[1:]
	}
	u, ok := integerMagnitude(s, math.MaxUint64)
	if !ok || (neg && u != 0) {
		return 0, false
	}
	return u, true
}

// integerMagnitude reads validated JSON number text without a sign and
// reports whether its exact value is an integer at most limit.
func integerMagnitude(s string, limit uint64) (uint64, bool) {
	cutoff, remainder := limit/10, limit%10
	var u uint64
	for i := range len(s) {
		d := uint64(s[i] - '0')
		if d > 9 || u > cutoff || (u == cutoff && d > remainder) {
			return decimalMagnitude(s, limit)
		}
		u = u*10 + d
	}
	return u, true
}

// decimalMagnitude handles decimal and exponent notation without allocating.
// At most 20 significant integer digits are accumulated; any remaining
// mantissa digits must be zeros, and the exponent is bounded by the text length.
func decimalMagnitude(s string, limit uint64) (uint64, bool) {
	e := strings.IndexByte(s, 'e')
	if e < 0 {
		e = strings.IndexByte(s, 'E')
	}
	mantissa := s
	if e >= 0 {
		mantissa = s[:e]
	}
	first := 0
	for first < len(mantissa) && (mantissa[first] == '0' || mantissa[first] == '.') {
		first++
	}
	if first == len(mantissa) {
		return 0, true
	}
	var exp int64
	if e >= 0 {
		i := e + 1
		neg := s[i] == '-'
		if neg || s[i] == '+' {
			i++
		}
		bound := int64(len(mantissa)) + 20
		for ; i < len(s); i++ {
			exp = exp*10 + int64(s[i]-'0')
			if exp > bound {
				return 0, false
			}
		}
		if neg {
			exp = -exp
		}
	}
	point := strings.IndexByte(mantissa, '.')
	digits := int64(len(mantissa) - first)
	if point >= 0 {
		exp -= int64(len(mantissa) - point - 1)
		if point >= first {
			digits--
		}
	}
	width := digits + exp
	if width <= 0 || width > 20 {
		return 0, false
	}
	cutoff, remainder := limit/10, limit%10
	var u uint64
	i := first
	for ; i < len(mantissa) && width > 0; i++ {
		if i == point {
			continue
		}
		d := uint64(mantissa[i] - '0')
		if u > cutoff || (u == cutoff && d > remainder) {
			return 0, false
		}
		u = u*10 + d
		width--
	}
	if point >= i {
		if tail := mantissa[i:point]; strings.Count(tail, "0") != len(tail) {
			return 0, false
		}
		i = point + 1
	}
	if tail := mantissa[i:]; strings.Count(tail, "0") != len(tail) {
		return 0, false
	}
	for ; width > 0; width-- {
		if u > cutoff {
			return 0, false
		}
		u *= 10
	}
	return u, true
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
		for i, m := range v.members() {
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
		for _, m := range v.members() {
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
// are immutable, v must point to a zero Value, e.g. new(Value), and must not
// be nil; unmarshaling into a Value that already holds a JSON value returns an
// error. A Value must not be unmarshaled into once it is part of a shared tree.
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

// errNotZeroValue is returned when unmarshaling into a Value that already
// holds a JSON value. Values may be shared (for example [Null] and [Bool]
// return shared instances, and query results point into the document), so
// they are never modified in place.
var errNotZeroValue = errors.New("jsonpath: cannot unmarshal into a non-zero Value")

func (v *Value) checkUnmarshal() error {
	if v.kind != jsontext.KindInvalid {
		return errNotZeroValue
	}
	return nil
}

// ErrTrailingData is returned when another JSON token follows a complete
// JSON value. Malformed trailing input returns a decoder syntax error instead.
var ErrTrailingData = errors.New("jsonpath: unexpected data after top-level JSON value")

// ValueOf converts x into a *Value by encoding it with encoding/json/v2.
// A non-nil *Value is returned as is; a nil *Value becomes JSON null.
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
// A number outside the range of float64 (such as 1e400) is reported as
// [ErrNumberOutOfRange]. A number that underflows to zero is accepted, as
// IEEE 754 arithmetic rounds it.
func ParseJSON(data []byte, opts ...jsontext.Options) (*Value, error) {
	if len(opts) == 0 {
		return parseJSONBytes(data)
	}
	// A *bytes.Buffer lets jsontext decode straight out of data instead of
	// copying it into a growing internal buffer.
	return readJSON(bytes.NewBuffer(data), true, opts)
}

// parseJSONBytes validates and decodes the default JSON representation in one
// pass. Explicit options retain the general decoder; invalid input also falls
// back to it, on the cold path, for its precise syntax error and location.
func parseJSONBytes(data []byte) (*Value, error) {
	var d jsonDecoder
	d.data = data
	d.at = rawSpace(data, 0)
	var v *Value
	var ok bool
	if d.at < len(data) && data[d.at] == '"' {
		// Keep a standalone leaf and its text in one allocation, without slab
		// siblings that a retained scalar would otherwise keep alive.
		end, esc, valid := scanJSONString(data, d.at)
		if !valid {
			d.err = errByteSyntax
		} else {
			v, d.err = standaloneText(jsontext.KindString, d.vd.unquote(data[d.at:end], esc))
			d.at, ok = end, d.err == nil
		}
	} else if d.at < len(data) && (data[d.at] == '-' || data[d.at] >= '0' && data[d.at] <= '9') {
		end, valid := scanJSONNumber(data, d.at)
		if !valid {
			d.err = errByteSyntax
		} else {
			v, d.err = standaloneText(jsontext.KindNumber, data[d.at:end])
			d.at, ok = end, d.err == nil
		}
	} else {
		v, ok = d.decodeValue(0)
	}
	if ok {
		d.at = rawSpace(data, d.at)
		if d.at == len(data) {
			return v, nil
		}
		d.err = errByteSyntax
	}
	if d.err != nil {
		// Syntax validation used to finish before number conversion and length
		// checks. Replaying every error through the old path preserves that
		// error precedence as well as the precise syntax diagnostics.
		return readJSON(bytes.NewBuffer(data), true, nil)
	}
	panic("jsonpath: byte decoder stopped without a value or error")
}

// ReadJSON reads a single JSON text from r, which must contain nothing else
// apart from whitespace. Extra JSON tokens produce [ErrTrailingData]; malformed
// trailing input produces a decoder syntax error. Numbers outside the range
// of float64 are rejected with [ErrNumberOutOfRange], like [ParseJSON].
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

// DecodeValue reads the next JSON value from dec, including a value nested
// inside a document the caller is navigating. It consumes only that value and
// does not check for trailing data. The decoder's options govern duplicate
// member names and invalid UTF-8. Numbers outside the range of float64 are
// rejected with [ErrNumberOutOfRange], like [ParseJSON].
//
// It returns [ErrNilInput] for a nil decoder and [io.EOF] when no value remains
// at the top level. Premature EOF within a value returns an error matching
// [io.ErrUnexpectedEOF]. After a decoding error other than io.EOF, the decoder
// state is unspecified.
func DecodeValue(dec *jsontext.Decoder) (*Value, error) {
	if dec == nil {
		return nil, ErrNilInput
	}
	if dec.PeekKind() == jsontext.KindInvalid {
		_, err := dec.ReadToken()
		return nil, err
	}
	return decodeValue(dec, false, false)
}

// newDecoder leaves duplicate name checking to the value decoder only with
// default options. The decoded Members already hold the names, so checking
// those avoids maintaining a second set of names in jsontext. Explicit options
// keep jsontext's checks and semantics, including allowing duplicate names.
func newDecoder(r io.Reader, opts []jsontext.Options) (*jsontext.Decoder, bool) {
	if len(opts) == 0 {
		return jsontext.NewDecoder(r, jsontext.AllowDuplicateNames(true)), true
	}
	return jsontext.NewDecoder(r, opts...), false
}

// decodeValue reads a single JSON value from dec. checkNames enables the check
// delegated by newDecoder. buffered reports that dec reads from a byte slice,
// see valueDecoder.value.
func decodeValue(dec *jsontext.Decoder, checkNames, buffered bool) (*Value, error) {
	d := valueDecoder{checkNames: checkNames, buffered: buffered}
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
// their entries, see block.
//
// The elements and members of the containers being decoded are collected on
// the stack of the decoding function (see stage), and those of larger
// containers on shared stacks, so that each container's slice is allocated
// once with its exact length instead of being grown by appending. Popped
// entries of the shared stacks are cleared so that a reused decoder does not
// keep earlier values alive.
//
// While a filter tests one candidate, d.scoped redirects leaf, text, name and
// container creation to the reusable checkpointable result arena of d (see
// valueArena) instead of these result slabs. A candidate that the filter
// rejects rolls the arena back for reuse; a candidate that passes keeps its
// arena slots as persistent result storage, without a copy.
type valueDecoder struct {
	// checkNames is only set when newDecoder delegates duplicate detection.
	checkNames bool
	// buffered reports that the decoder reads from a byte slice, so that a
	// value can be read as text without holding it in memory twice, see
	// value.
	buffered bool
	leaves   []Value // unused part of the current leaf slab
	slab     uint32  // size of the current leaf slab
	textSlab uint32  // size of the current text slab
	text     []byte  // unused part of the current text slab
	unquoted []byte  // scratch buffer of unquote
	elems    []*Value
	members  []Member
	// names caches recent member names, see nameOf. namesUsed reports that
	// it may hold any, so that reset only clears it then.
	names     [nameCacheSize]string
	namesUsed bool
	// scoped redirects leaf, text, name and container creation to the
	// checkpointable result arena used for filter candidates. scopeAlias lets
	// a scratch-only scope keep number text in the validated input instead of
	// copying it into the arena. arena is allocated only when a filter scope is
	// actually used, so ordinary decoding does not carry its storage.
	scoped     bool
	scopeAlias bool
	arena      *valueArena
}

// nameCacheSize is the number of entries of the member name cache of a
// valueDecoder.
const nameCacheSize = 64

// decode reads the next JSON value from dec. Values from different calls
// never share a slab, so keeping one of them does not keep the others alive.
func (d *valueDecoder) decode(dec *jsontext.Decoder) (*Value, error) {
	d.reset()
	if k := dec.PeekKind(); k == jsontext.KindString || k == jsontext.KindNumber {
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		if k == jsontext.KindString {
			raw = d.unquote(raw, true)
		}
		return standaloneText(k, raw)
	}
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
	if d.namesUsed {
		// The cached names are text of the slabs of the previous value.
		clear(d.names[:])
		d.namesUsed = false
	}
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
		d.leaves = make([]Value, int(d.slab))
	}
	v := &d.leaves[0]
	d.leaves = d.leaves[1:]
	return v
}

// value reads the next JSON value from dec.
//
// With a buffered decoder, the value is read as text with ReadValue, which
// validates it with a byte scan and aliases the input, and is then decoded
// from that text by rawValue, including any delegated name check. That is faster
// than reading it token by token: the bookkeeping of every token costs more than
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
	if err == jsontext.ErrDuplicateName {
		// Re-scan only rejected input to obtain jsontext's full relative location.
		_, err = jsontext.NewDecoder(bytes.NewBuffer(raw)).ReadValue()
		if e, ok := err.(*jsontext.SyntacticError); ok {
			e.ByteOffset += dec.InputOffset() - int64(len(raw))
			e.JSONPointer = dec.StackPointer() + e.JSONPointer
		}
	}
	return v, err
}

// token is value for a decoder that is not buffered: it reads the next JSON
// value from dec token by token.
//
// Strings and numbers are read as text with ReadValue rather than as tokens,
// and copied into the text slabs like rawValue does: the string of a token
// would be an allocation of its own for every one of them.
func (d *valueDecoder) token(dec *jsontext.Decoder) (*Value, error) {
	switch k := dec.PeekKind(); k {
	case jsontext.KindString, jsontext.KindNumber:
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		if k == jsontext.KindString {
			raw = d.unquote(raw, true)
		}
		return d.leafText(k, raw)
	}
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
	case jsontext.KindBeginArray:
		return d.tokenArray(dec)
	case jsontext.KindBeginObject:
		return d.tokenObject(dec)
	}
	return nil, fmt.Errorf("jsonpath: unexpected JSON token %v", tok.Kind())
}

// tokenArray is token for an array whose '[' has been read.
func (d *valueDecoder) tokenArray(dec *jsontext.Decoder) (*Value, error) {
	var s stage[*Value]
	for dec.PeekKind() != jsontext.KindEndArray {
		if !fitsLen(s.n + 1) {
			return nil, errValueTooLong
		}
		e, err := d.token(dec)
		if err != nil {
			return nil, err
		}
		s.add(&d.elems, e)
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	return d.endArray(&s), nil
}

// tokenObject is token for an object whose '{' has been read.
func (d *valueDecoder) tokenObject(dec *jsontext.Decoder) (*Value, error) {
	var s stage[Member]
	var names map[string]struct{} // built past dupNameThreshold, see duplicateName
	var bloom uint64
	for dec.PeekKind() != jsontext.KindEndObject {
		if !fitsLen(s.n + 1) {
			return nil, errValueTooLong
		}
		// Like a string value, the name is read as text, see token.
		q, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		key := d.nameOf(d.unquote(q, true))
		if d.checkNames && duplicateName(s.entries(d.members), key, &names, &bloom) {
			return nil, &jsontext.SyntacticError{
				ByteOffset:  dec.InputOffset() - int64(len(q)),
				JSONPointer: dec.StackPointer(),
				Err:         jsontext.ErrDuplicateName,
			}
		}
		val, err := d.token(dec)
		if err != nil {
			return nil, err
		}
		s.add(&d.members, Member{Name: key, Value: val})
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	return d.endObject(&s), nil
}

// rawValue decodes the JSON value that starts at b[i], and returns it together
// with the index right after it. b is text that a jsontext.Decoder has already
// validated for syntax, so only any delegated name check is needed; the result
// is the value that reading it token by token would give. The text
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
		return d.rawArray(b, i)
	case '{':
		return d.rawObject(b, i, nil)
	}
	end := rawNumberEnd(b, i)
	v, err := d.leafText(jsontext.KindNumber, b[i:end])
	return v, end, err
}

// rawArray is rawValue for the array that starts at b[i].
func (d *valueDecoder) rawArray(b []byte, i int) (*Value, int, error) {
	var s stage[*Value]
	for i = rawSpace(b, i+1); b[i] != ']'; i = rawNext(b, i) {
		if !fitsLen(s.n + 1) {
			return nil, 0, errValueTooLong
		}
		e, end, err := d.rawValue(b, i)
		if err != nil {
			return nil, 0, err
		}
		s.add(&d.elems, e)
		i = end
	}
	return d.endArray(&s), i + 1, nil
}

// rawObject is rawValue for the object that starts at b[i]. If names is not
// nil, only the members named in it are decoded, like decodeObject does, and
// the others are skipped by bytes.
func (d *valueDecoder) rawObject(b []byte, i int, names map[string]struct{}) (*Value, int, error) {
	var s stage[Member]
	var seen map[string]struct{} // built past dupNameThreshold, see duplicateName
	var bloom uint64
	for i = rawSpace(b, i+1); b[i] != '}'; i = rawNext(b, i) {
		nameEnd, esc := rawStringEnd(b, i)
		name := d.unquote(b[i:nameEnd], esc)
		i = rawSpace(b, rawSpace(b, nameEnd)+1) // past the colon
		if names != nil {
			// The name is looked up without being made a string first.
			if _, keep := names[string(name)]; !keep {
				i = rawValueEnd(b, i)
				continue
			}
		}
		if !fitsLen(s.n + 1) {
			return nil, 0, errValueTooLong
		}
		key := d.nameOf(name)
		if d.checkNames && duplicateName(s.entries(d.members), key, &seen, &bloom) {
			return nil, 0, jsontext.ErrDuplicateName
		}
		v, end, err := d.rawValue(b, i)
		if err != nil {
			return nil, 0, err
		}
		s.add(&d.members, Member{Name: key, Value: v})
		i = end
	}
	return d.endObject(&s), i + 1, nil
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
		d.text = make([]byte, max(int(d.textSlab), n))
	}
	copy(d.text, b)
	s := unsafe.String(&d.text[0], n)
	d.text = d.text[n:]
	return s
}

// nameOf is textOf for a member name. Documents usually repeat the same few
// names in every object of a kind, so recent names are kept in a small
// direct-mapped cache, and a name found there is shared instead of copied
// again: comparing it costs less than copying it, and the text slabs fill up
// more slowly.
func (d *valueDecoder) nameOf(b []byte) string {
	n := len(b)
	if n == 0 {
		return ""
	}
	h := nameHash(b)
	if s := d.names[h]; s == string(b) {
		return s
	}
	if d.scoped {
		// Keep the name in the arena until the candidate commits; only then
		// may the cache point at it.
		s := d.arena.text(b)
		d.arena.pendingNames = append(d.arena.pendingNames, s)
		return s
	}
	s := d.textOf(b)
	d.names[h] = s
	d.namesUsed = true
	return s
}

// nameHash returns the name cache slot of a non-empty name.
func nameHash[T ~string | ~[]byte](s T) int {
	return int((uint(len(s)) + 7*uint(s[0]) + 31*uint(s[len(s)-1])) % nameCacheSize)
}

// leafText returns a string or number, of the given kind, whose content or
// literal text is b, which must be valid number text for a number. The text
// is copied.
func (d *valueDecoder) leafText(kind jsontext.Kind, b []byte) (*Value, error) {
	if !fitsLen(len(b)) {
		return nil, errValueTooLong
	}
	if d.scoped {
		return d.scopedLeafText(kind, b)
	}
	s := d.textOf(b)
	v := d.leaf()
	*v = Value{kind: kind, l: uint32(len(s)), p: unsafe.Pointer(unsafe.StringData(s))}
	if kind == jsontext.KindNumber {
		f, ok := numberValue(s)
		if !ok {
			return nil, ErrNumberOutOfRange
		}
		v.f = f
	}
	return v, nil
}

// scopedLeafText is leafText into the checkpointable result arena. Strings
// are copied into arena text; numbers are parsed from the validated input text
// directly, and are copied unless this is a scratch-only scope whose result is
// always rolled back.
func (d *valueDecoder) scopedLeafText(kind jsontext.Kind, b []byte) (*Value, error) {
	if kind == jsontext.KindNumber {
		raw := ""
		if len(b) > 0 {
			raw = unsafe.String(&b[0], len(b))
		}
		f, ok := numberValue(raw)
		if !ok {
			return nil, ErrNumberOutOfRange
		}
		text := raw
		if !d.scopeAlias {
			text = d.arena.text(b)
		}
		v := d.arena.newValue()
		*v = Value{kind: kind, l: uint32(len(text)), p: unsafe.Pointer(unsafe.StringData(text)), f: f}
		return v, nil
	}
	s := d.arena.text(b)
	v := d.arena.newValue()
	*v = Value{kind: kind, l: uint32(len(s)), p: unsafe.Pointer(unsafe.StringData(s))}
	return v, nil
}

// standaloneText keeps a small leaf and its copied text in one allocation.
// Unlike a slab, the block contains no sibling leaves that a result can retain.
func standaloneText(kind jsontext.Kind, text []byte) (*Value, error) {
	if !fitsLen(len(text)) {
		return nil, errValueTooLong
	}
	var v *Value
	switch n := len(text); {
	case n <= 8:
		v = newBlock[[8]byte](kind, text)
	case n <= 16:
		v = newBlock[[16]byte](kind, text)
	case n <= 32:
		v = newBlock[[32]byte](kind, text)
	case n <= 64:
		v = newBlock[[64]byte](kind, text)
	default:
		s := string(text)
		v = &Value{kind: kind, l: uint32(n), p: unsafe.Pointer(unsafe.StringData(s))}
	}
	if kind == jsontext.KindNumber {
		f, ok := numberValue(v.str())
		if !ok {
			return nil, ErrNumberOutOfRange
		}
		v.f = f
	}
	return v, nil
}

// stageSize is the number of entries of a container that stage holds on the
// stack. It is the size of the largest block, see block.
const stageSize = 8

// stage collects the entries of a container being decoded. The first
// stageSize of them are kept in small, which is a local variable of the
// decoding function and therefore lives on its stack: storing a pointer there
// needs no write barrier, while every pointer stored in the heap needs one
// whenever the garbage collector is marking, which the allocation rate of a
// decode makes frequent. Nothing has to be cleared afterwards either. Larger
// containers spill their entries onto the shared stack of the decoder (d.elems
// or d.members), from index start on, see add.
type stage[T any] struct {
	small [stageSize]T
	n     int // number of entries
	start int // index of the first entry on the shared stack once spilled
}

// add appends e to the entries, spilling them all onto *spill once there are
// more than fit in small. Containers nested in this one have been popped from
// *spill by then, so the entries are contiguous on it.
func (s *stage[T]) add(spill *[]T, e T) {
	if s.n < len(s.small) {
		s.small[s.n] = e
	} else {
		if s.n == len(s.small) {
			s.start = len(*spill)
			*spill = append(*spill, s.small[:]...)
		}
		*spill = append(*spill, e)
	}
	s.n++
}

// entries returns the collected entries from the local stage or shared stack.
func (s *stage[T]) entries(spill []T) []T {
	if s.n <= len(s.small) {
		return s.small[:s.n]
	}
	return spill[s.start:]
}

// endArray returns the array of the elements collected by s, popping them
// from d.elems if they were spilled.
func (d *valueDecoder) endArray(s *stage[*Value]) *Value {
	if s.n <= len(s.small) {
		if d.scoped {
			return d.arena.arrayOf(s.small[:s.n])
		}
		return arrayOf(s.small[:s.n])
	}
	return d.popArray(s.start)
}

// endObject is endArray for the members of an object.
func (d *valueDecoder) endObject(s *stage[Member]) *Value {
	if s.n <= len(s.small) {
		if d.scoped {
			return d.arena.objectOf(s.small[:s.n])
		}
		return objectOf(s.small[:s.n])
	}
	return d.popObject(s.start)
}

// popArray returns the array of the elements collected on d.elems from index
// start on, and pops them.
func (d *valueDecoder) popArray(start int) *Value {
	var v *Value
	if d.scoped {
		v = d.arena.arrayOf(d.elems[start:])
	} else {
		v = arrayOf(d.elems[start:])
	}
	clear(d.elems[start:])
	d.elems = d.elems[:start]
	return v
}

// popObject is like popArray for the members collected on d.members.
func (d *valueDecoder) popObject(start int) *Value {
	var v *Value
	if d.scoped {
		v = d.arena.objectOf(d.members[start:])
	} else {
		v = objectOf(d.members[start:])
	}
	clear(d.members[start:])
	d.members = d.members[:start]
	return v
}

// arrayOf returns an array Value of a copy of elems.
func arrayOf(elems []*Value) *Value {
	switch len(elems) {
	case 0:
		return emptyArray
	case 1:
		return newBlock[[1]*Value](jsontext.KindBeginArray, elems)
	case 2:
		return newBlock[[2]*Value](jsontext.KindBeginArray, elems)
	case 3:
		return newBlock[[3]*Value](jsontext.KindBeginArray, elems)
	case 4:
		return newBlock[[4]*Value](jsontext.KindBeginArray, elems)
	case 5, 6:
		return newBlock[[6]*Value](jsontext.KindBeginArray, elems)
	case 7, 8:
		return newBlock[[8]*Value](jsontext.KindBeginArray, elems)
	}
	return newArray(append(make([]*Value, 0, len(elems)), elems...))
}

// objectOf returns an object Value of a copy of members.
func objectOf(members []Member) *Value {
	switch len(members) {
	case 0:
		return emptyObject
	case 1:
		return newBlock[[1]Member](jsontext.KindBeginObject, members)
	case 2:
		return newBlock[[2]Member](jsontext.KindBeginObject, members)
	case 3:
		return newBlock[[3]Member](jsontext.KindBeginObject, members)
	case 4:
		return newBlock[[4]Member](jsontext.KindBeginObject, members)
	case 5, 6:
		return newBlock[[6]Member](jsontext.KindBeginObject, members)
	case 7, 8:
		return newBlock[[8]Member](jsontext.KindBeginObject, members)
	}
	v, ms := newObject(len(members))
	copy(ms, members)
	return v
}

// block is a Value allocated together with its entries or standalone leaf text,
// whose backing array A holds up to a few of them. Most containers of a
// document are small, and allocating each of them in one piece instead of two
// saves the allocations and lets the garbage collector scan one object instead
// of several. A block only holds its own container, so keeping the container
// keeps nothing else alive. A block object has far fewer than indexThreshold
// members, so it needs no index slot, see Value.index.
type block[A any] struct {
	v Value
	e A
}

// newBlock returns a Value of the given kind and a copy of entries, which
// must be *Value elements for an array, Members for an object, or text bytes
// for a string or number, and fit in A.
//
// The entries are copied one by one: copy calls typedslicecopy, whose cost is
// significant for the few entries of a block.
func newBlock[A, T any](kind jsontext.Kind, entries []T) *Value {
	b := new(block[A])
	e := unsafe.Slice((*T)(unsafe.Pointer(&b.e)), len(entries))
	//lint:ignore S1001 copy calls typedslicecopy, which is slower for a few entries.
	for i, x := range entries {
		e[i] = x
	}
	b.v = Value{kind: kind, l: uint32(len(e)), p: unsafe.Pointer(unsafe.SliceData(e))}
	return &b.v
}

// dupNameThreshold is the number of members of the object being decoded from
// which duplicate names are looked up in a map instead of by scanning the names
// decoded so far. Below it a scan is cheaper, since a comparison usually fails
// on the length or the first byte, and this is roughly where jsontext switches
// from scanning its concatenated names to a map too.
const dupNameThreshold = 64

// duplicateName reports whether key is already the name of one of members, the
// members of the object being decoded so far, and otherwise records it in
// *names, which holds the names of the object once it grows past
// dupNameThreshold. bloom is the duplicate-name filter of the object, see
// bloomAdd.
func duplicateName(members []Member, key string, names *map[string]struct{}, bloom *uint64) bool {
	if *names == nil && len(members) < dupNameThreshold {
		if !bloomAdd(bloom, key) {
			return false
		}
		for i := range members {
			if members[i].Name == key {
				return true
			}
		}
		return false
	}
	return duplicateKeys(members, nil, key, names)
}

// duplicateStrings is duplicateName for an object whose names are held without
// their values, as in the byte scanner's per-object name stages.
func duplicateStrings(keys []string, key string, names *map[string]struct{}, bloom *uint64) bool {
	if *names == nil && len(keys) < dupNameThreshold {
		if !bloomAdd(bloom, key) {
			return false
		}
		for i := range keys {
			if keys[i] == key {
				return true
			}
		}
		return false
	}
	return duplicateKeys(nil, keys, key, names)
}

// bloomAdd records key in the duplicate-name filter of an object and reports
// whether a name with the same bit has already been recorded. The filter is
// one word of bits keyed by the length and first and last bytes of the name: a
// name whose bit is clear cannot have been recorded, so it is known to be new
// without scanning the names decoded so far. False positives (two names
// sharing a bit) only cost one scan, so no false negative is possible.
func bloomAdd(bloom *uint64, key string) bool {
	n := len(key)
	h := uint64(n)
	if n > 0 {
		h = h*31 + uint64(key[0])
		if n > 1 {
			h = h*31 + uint64(key[n-1])
		}
	}
	bit := uint64(1) << (h & 63)
	if *bloom&bit != 0 {
		return true
	}
	*bloom |= bit
	return false
}

// duplicateKeys is the common implementation of duplicateName and
// duplicateStrings. Exactly one of members and keys is non-nil.
func duplicateKeys(members []Member, keys []string, key string, names *map[string]struct{}) bool {
	if *names == nil {
		n := len(members)
		if members == nil {
			n = len(keys)
		}
		m := make(map[string]struct{}, 2*n)
		if members != nil {
			for i := range members {
				m[members[i].Name] = struct{}{}
			}
		} else {
			for _, k := range keys {
				m[k] = struct{}{}
			}
		}
		*names = m
	}
	if _, ok := (*names)[key]; ok {
		return true
	}
	(*names)[key] = struct{}{}
	return false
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
		if !fitsLen(len(d.members) - start + 1) {
			return nil, errValueTooLong
		}
		key := d.nameOf(name)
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

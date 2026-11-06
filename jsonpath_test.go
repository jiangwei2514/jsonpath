package jsonpath

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

const bookstore = `{
  "store": {
    "book": [
      {"category": "reference", "author": "Nigel Rees", "title": "Sayings of the Century", "price": 8.95},
      {"category": "fiction", "author": "Evelyn Waugh", "title": "Sword of Honour", "price": 12.99},
      {"category": "fiction", "author": "Herman Melville", "title": "Moby Dick", "isbn": "0-553-21311-3", "price": 8.99},
      {"category": "fiction", "author": "J. R. R. Tolkien", "title": "The Lord of the Rings", "isbn": "0-395-19395-8", "price": 22.99}
    ],
    "bicycle": {"color": "red", "price": 399}
  }
}`

// TestRFCExamples covers the examples of RFC 9535 Section 1.5 (Table 2).
func TestRFCExamples(t *testing.T) {
	doc, err := ParseJSON([]byte(bookstore))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		query string
		want  string
	}{
		{`$.store.book[*].author`, `["Nigel Rees","Evelyn Waugh","Herman Melville","J. R. R. Tolkien"]`},
		{`$..author`, `["Nigel Rees","Evelyn Waugh","Herman Melville","J. R. R. Tolkien"]`},
		{`$.store.*.color`, `["red"]`},
		{`$.store..price`, `[8.95,12.99,8.99,22.99,399]`},
		{`$..book[2]`, `[{"category":"fiction","author":"Herman Melville","title":"Moby Dick","isbn":"0-553-21311-3","price":8.99}]`},
		{`$..book[2].author`, `["Herman Melville"]`},
		{`$..book[2].publisher`, `[]`},
		{`$..book[-1].title`, `["The Lord of the Rings"]`},
		{`$..book[0,1].title`, `["Sayings of the Century","Sword of Honour"]`},
		{`$..book[:2].title`, `["Sayings of the Century","Sword of Honour"]`},
		{`$..book[?@.isbn].title`, `["Moby Dick","The Lord of the Rings"]`},
		{`$..book[?@.price<10].title`, `["Sayings of the Century","Moby Dick"]`},
		{`$..book[?match(@.author, '.*Tolkien')].price`, `[22.99]`},
		{`$..book[?search(@.title, 'of')].title`, `["Sayings of the Century","Sword of Honour","The Lord of the Rings"]`},
		{`$.store.book[?length(@.title) > 15].title`, `["Sayings of the Century","The Lord of the Rings"]`},
		{`$.store[?count(@.*) == 2]`, `[{"color":"red","price":399}]`},
		{`$.store.book[?value(@..isbn) == '0-553-21311-3'].author`, `["Herman Melville"]`},
		{`$.store.book[?!(@.price < 10 || @.category == 'fiction')].title`, `[]`},
	}
	for _, tt := range tests {
		got := Array(MustParse(tt.query).Query(doc).Values()...)
		want, _ := ParseJSON([]byte(tt.want))
		if !got.Equal(want) {
			t.Errorf("%s\n got: %v\nwant: %v", tt.query, got, want)
		}
	}
	if n := len(MustParse(`$..*`).Query(doc)); n != 27 {
		t.Errorf("$..* returned %d nodes, want 27", n)
	}
}

func TestLocations(t *testing.T) {
	doc, _ := ParseJSON([]byte(`{"a":[{"x'\\y\u0001/~":1}]}`))
	nodes := MustParse(`$.a[0].*`).Query(doc)
	if len(nodes) != 1 {
		t.Fatalf("got %d nodes", len(nodes))
	}
	if got, want := nodes[0].Path(), `$['a'][0]['x\'\\y\u0001/~']`; got != want {
		t.Errorf("Path() = %s, want %s", got, want)
	}
	if got, want := nodes[0].Pointer(), jsontext.Pointer("/a/0/x'\\y\x01~1~0"); got != want {
		t.Errorf("Pointer() = %q, want %q", got, want)
	}
	if got := MustParse(`$`).Query(doc)[0].Path(); got != "$" {
		t.Errorf("root Path() = %s", got)
	}
}

func TestSyntaxErrors(t *testing.T) {
	for _, q := range []string{
		``, `@`, `$.`, `$..`, `$[`, `$[01]`, `$[-0]`, `$[9007199254740992]`,
		`$[?@.a==]`, `$[?true]`, `$[?@.* == 1]`, `$[?length(@.*) == 1]`,
		`$[?count(1) == 1]`, `$[?match(@, 'a') == true]`, `$[?value(@.a)]`,
		`$[?foo(@)]`, `$['\u00']`, `$["\uD800"]`, `$[?@.a == 1.]`,
	} {
		_, err := Parse(q)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("Parse(%q) error = %v, want *SyntaxError", q, err)
		}
	}
}

func TestCustomFunction(t *testing.T) {
	p := NewParser()
	err := p.Register(&Function{
		Name:   "upper",
		Params: []Type{ValueType},
		Result: ValueType,
		Call: func(args []any) any {
			v, _ := args[0].(*Value)
			if v.Kind() != jsontext.KindString {
				return (*Value)(nil)
			}
			return String(strings.ToUpper(v.Text()))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(&Function{Name: "Bad", Result: ValueType, Call: func([]any) any { return nil }}); err == nil {
		t.Error("Register accepted invalid function name")
	}
	path, err := p.Parse(`$[?upper(@.name) == 'BOB'].id`)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := path.QueryJSON([]byte(`[{"name":"alice","id":1},{"name":"bob","id":2}]`))
	if err != nil {
		t.Fatal(err)
	}
	if got := Array(nodes.Values()...).String(); got != `[2]` {
		t.Errorf("got %s", got)
	}
	if _, err := Parse(`$[?upper(@.name)]`); err == nil {
		t.Error("default parser accepted unknown function")
	}
}

func TestIRegexp(t *testing.T) {
	tests := []struct {
		pattern, input string
		full, match    bool
	}{
		{`a.c`, "abc", true, true},
		{`a.c`, "a\nc", true, false},
		{`a.c`, "a\u2028c", true, true},
		{`[a-c]+`, "abcabc", true, true},
		{`[^a-c]`, "d", true, true},
		{`[-a]`, "-", true, true},
		{`\p{Lu}\p{Ll}*`, "Hello", true, true},
		{`\P{L}`, "1", true, true},
		{`a{2,3}`, "aaaa", true, false},
		{`b`, "abc", false, true},
		{`(ab|cd)+`, "abcdab", true, true},
		{`\.`, "x", true, false},
	}
	for _, tt := range tests {
		re, err := compileIRegexp(tt.pattern, tt.full)
		if err != nil {
			t.Errorf("compileIRegexp(%q): %v", tt.pattern, err)
			continue
		}
		if got := re.MatchString(tt.input); got != tt.match {
			t.Errorf("%q match %q = %v, want %v", tt.pattern, tt.input, got, tt.match)
		}
	}
	for _, bad := range []string{`\d`, `\w`, `a**`, `a*?`, `(?:a)`, `[]`, `[a-b-c]`, `\p{Xx}`, `(a`, `a)`, `a{3,2}`, `\b`} {
		if _, err := compileIRegexp(bad, true); err == nil {
			t.Errorf("compileIRegexp(%q) succeeded, want error", bad)
		}
	}
}

func TestValueJSON(t *testing.T) {
	const src = `{"b":[1,2.50,-0,1e3,"x\u00e9\n"],"a":{"z":null,"y":true,"x":false}}`
	v, err := ParseJSON([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), `{"b":[1,2.50,-0,1e3,"xé\n"],"a":{"z":null,"y":true,"x":false}}`; got != want {
		t.Errorf("String() = %s, want %s", got, want)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var w Value
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	if !v.Equal(&w) {
		t.Errorf("round trip mismatch: %v vs %v", v, &w)
	}
	if v.Get("b").Index(-1).Text() != "xé\n" || v.Get("b").Index(3).Float() != 1000 {
		t.Error("accessors returned unexpected values")
	}
	for _, bad := range []string{`{"a":1,"a":2}`, `[1,]`, `"\xff"`, `1 2`, ``} {
		if _, err := ParseJSON([]byte(bad)); err == nil {
			t.Errorf("ParseJSON(%q) succeeded, want error", bad)
		}
	}
	if !slices.Equal(MustParse(`$.a.*`).Query(v).Paths(), []string{`$['a']['z']`, `$['a']['y']`, `$['a']['x']`}) {
		t.Error("object member order not preserved")
	}
}

func TestValueImmutable(t *testing.T) {
	if err := json.Unmarshal([]byte(`1`), Null()); !errors.Is(err, ErrNotZeroValue) {
		t.Errorf("Unmarshal into Null() error = %v, want ErrNotZeroValue", err)
	}
	if err := Bool(true).UnmarshalJSON([]byte(`false`)); !errors.Is(err, ErrNotZeroValue) {
		t.Errorf("UnmarshalJSON into Bool(true) error = %v", err)
	}
	if Null().Kind() != jsontext.KindNull || !Bool(true).Bool() {
		t.Fatal("shared constants were modified")
	}

	elems := []*Value{nil, Int(1)}
	a := Array(elems...)
	elems[1] = Int(2)
	if elems[0] != nil || a.String() != `[null,1]` {
		t.Errorf("Array: input = %v, value = %s", elems, a)
	}
	members := []Member{{Name: "a"}}
	o := Object(members...)
	members[0].Name = "b"
	if members[0].Value != nil || o.String() != `{"a":null}` {
		t.Errorf("Object: input = %v, value = %s", members, o)
	}

	if b, err := json.Marshal(&Value{}); err != nil || string(b) != `null` {
		t.Errorf("Marshal(zero Value) = %s, %v", b, err)
	}
}

// TestValueSize guards the memory layout of Value: every JSON scalar, array
// and object in a parsed document costs one Value.
func TestValueSize(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("layout checked on 64-bit platforms only")
	}
	if got := unsafe.Sizeof(Value{}); got != 64 {
		t.Errorf("unsafe.Sizeof(Value{}) = %d, want 64", got)
	}
	if got := unsafe.Sizeof(object{}); got != 32 {
		t.Errorf("unsafe.Sizeof(object{}) = %d, want 32", got)
	}
	if (&Value{}).Get("a") != nil || (&Value{}).Len() != 0 || (&Value{}).Members() != nil {
		t.Error("zero Value must behave as a non-object")
	}
}

// TestObjectLazyIndex checks that the name index of large objects is built on
// the second lookup only, and that lookups agree before and after.
func TestObjectLazyIndex(t *testing.T) {
	small := mustParseJSON(t, []byte(`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8}`))
	var ms []Member
	for i, name := range strings.Split("a b c d e f g h i a", " ") {
		ms = append(ms, Member{name, Int(int64(i + 1))})
	}
	large := Object(ms...) // 10 members, 9 distinct names

	state := func(v *Value) string {
		switch p := v.obj.index.Load(); p {
		case nil:
			return "none"
		case scannedOnce:
			return "scanned"
		default:
			return fmt.Sprintf("indexed(%d)", len(*p))
		}
	}
	check := func(v *Value, want string) {
		t.Helper()
		if got := state(v); got != want {
			t.Errorf("%v: index state = %s, want %s", v, got, want)
		}
	}

	check(small, "none")
	check(large, "none")
	for range 3 {
		small.Get("h")
	}
	check(small, "none")

	lookups := []struct {
		name string
		want *Value
	}{{"i", Int(9)}, {"a", Int(1)}, {"z", nil}, {"h", Int(8)}}
	for i, lk := range lookups {
		if got := large.Get(lk.name); !got.Equal(lk.want) {
			t.Errorf("lookup %d: Get(%q) = %v, want %v", i, lk.name, got, lk.want)
		}
		if i == 0 {
			check(large, "scanned")
		}
	}
	check(large, "indexed(9)")

	// Concurrent first lookups on a shared value must agree.
	shared := mustParseJSON(t, []byte(`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9}`))
	done := make(chan bool)
	for range 8 {
		go func() {
			ok := true
			for _, m := range shared.Members() {
				ok = ok && shared.Get(m.Name) == m.Value
			}
			done <- ok
		}()
	}
	for range 8 {
		if !<-done {
			t.Error("concurrent Get returned a wrong member")
		}
	}
	check(shared, "indexed(9)")
}

func TestValueEqualDuplicates(t *testing.T) {
	dup := Object(Member{"a", Int(1)}, Member{"a", Int(2)})
	other := Object(Member{"a", Int(1)}, Member{"b", Int(2)})
	if dup.Equal(other) || other.Equal(dup) {
		t.Error("objects with different names compare equal")
	}
	single := Object(Member{"a", Int(1)})
	if !dup.Equal(single) || !single.Equal(dup) {
		t.Error("duplicate member should be shadowed by the first one")
	}
}

func TestValueAccessors(t *testing.T) {
	for _, tt := range []struct {
		src  string
		want int64
		ok   bool
	}{
		{`42`, 42, true}, {`-7`, -7, true}, {`1e3`, 1000, true}, {`2.0`, 2, true},
		{`9223372036854775807`, 9223372036854775807, true}, {`1.5`, 0, false},
		{`1e300`, 0, false}, {`"1"`, 0, false},
	} {
		v, err := ParseJSON([]byte(tt.src))
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := v.Int64(); got != tt.want || ok != tt.ok {
			t.Errorf("Int64(%s) = %d, %v; want %d, %v", tt.src, got, ok, tt.want, tt.ok)
		}
	}

	v, err := ValueOf(map[string]any{"a": []int{1, 2}})
	if err != nil || v.String() != `{"a":[1,2]}` {
		t.Errorf("ValueOf = %v, %v", v, err)
	}
	if x, _ := ValueOf(v); x != v {
		t.Error("ValueOf(*Value) should return its argument")
	}

	if _, err := ParseJSON([]byte(`1 2`)); !errors.Is(err, ErrTrailingData) {
		t.Errorf("ParseJSON trailing data error = %v", err)
	}
	if _, err := ParseJSON([]byte(`{"a":1,"a":2}`), jsontext.AllowDuplicateNames(true)); err != nil {
		t.Errorf("ParseJSON with AllowDuplicateNames: %v", err)
	}
}

func TestAs(t *testing.T) {
	parse := func(src string) *Value {
		t.Helper()
		v, err := ParseJSON([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	check := func(name string, got any, ok bool, want any, wantOK bool) {
		t.Helper()
		if ok != wantOK || got != want {
			t.Errorf("%s = %v, %v; want %v, %v", name, got, ok, want, wantOK)
		}
	}

	b, ok := parse(`true`).As[bool]()
	check("true.As[bool]", b, ok, true, true)
	b, ok = parse(`false`).As[bool]()
	check("false.As[bool]", b, ok, false, true)
	b, ok = parse(`1`).As[bool]()
	check("1.As[bool]", b, ok, false, false)

	s, ok := parse(`"a\"b"`).As[string]()
	check(`"a\"b".As[string]`, s, ok, `a"b`, true)
	s, ok = parse(`12`).As[string]()
	check("12.As[string]", s, ok, "", false)

	f, ok := parse(`1.5`).As[float64]()
	check("1.5.As[float64]", f, ok, 1.5, true)
	f, ok = parse(`1e400`).As[float64]()
	check("1e400.As[float64]", f, ok, 0.0, false)
	f32, ok := parse(`1e39`).As[float32]()
	check("1e39.As[float32]", f32, ok, float32(0), false)
	f32, ok = parse(`0.5`).As[float32]()
	check("0.5.As[float32]", f32, ok, float32(0.5), true)

	i, ok := parse(`2.0`).As[int]()
	check("2.0.As[int]", i, ok, 2, true)
	i, ok = parse(`1.5`).As[int]()
	check("1.5.As[int]", i, ok, 0, false)
	i8, ok := parse(`-128`).As[int8]()
	check("-128.As[int8]", i8, ok, int8(-128), true)
	i8, ok = parse(`128`).As[int8]()
	check("128.As[int8]", i8, ok, int8(0), false)
	u8, ok := parse(`-1`).As[uint8]()
	check("-1.As[uint8]", u8, ok, uint8(0), false)
	u8, ok = parse(`255`).As[uint8]()
	check("255.As[uint8]", u8, ok, uint8(255), true)
	u64, ok := parse(`18446744073709551615`).As[uint64]()
	check("max.As[uint64]", u64, ok, uint64(18446744073709551615), true)
	u64, ok = parse(`18446744073709551616`).As[uint64]()
	check("(max+1).As[uint64]", u64, ok, uint64(0), false)
	u64, ok = parse(`-0`).As[uint64]()
	check("-0.As[uint64]", u64, ok, uint64(0), true)

	arr := parse(`[1,2]`)
	if elems, ok := arr.As[[]*Value](); !ok || len(elems) != 2 {
		t.Errorf("[1,2].As[[]*Value] = %v, %v", elems, ok)
	}
	if elems, ok := parse(`{}`).As[[]*Value](); ok || elems != nil {
		t.Errorf("{}.As[[]*Value] = %v, %v", elems, ok)
	}
	if ms, ok := parse(`{"a":1}`).As[[]Member](); !ok || len(ms) != 1 || ms[0].Name != "a" {
		t.Errorf(`{"a":1}.As[[]Member] = %v, %v`, ms, ok)
	}
	if ms, ok := arr.As[[]Member](); ok || ms != nil {
		t.Errorf("[1,2].As[[]Member] = %v, %v", ms, ok)
	}
	if x, ok := arr.As[*Value](); !ok || x != arr {
		t.Errorf("As[*Value] = %v, %v", x, ok)
	}

	// Missing members yield a nil *Value; As must handle nil receivers.
	if f, ok := parse(`{}`).Get("price").As[float64](); ok || f != 0 {
		t.Errorf("missing.As[float64] = %v, %v", f, ok)
	}
	for _, v := range []*Value{nil, new(Value)} {
		if _, ok := v.As[*Value](); ok != (v != nil) {
			t.Errorf("(%#v).As[*Value] ok = %v", v, ok)
		}
		if _, ok := v.As[bool](); ok {
			t.Errorf("(%#v).As[bool] ok = true", v)
		}
		if _, ok := v.As[int](); ok {
			t.Errorf("(%#v).As[int] ok = true", v)
		}
	}
}

func TestParserAPI(t *testing.T) {
	var zp Parser
	if _, err := zp.Parse(`$[?length(@) > 1]`); err != nil {
		t.Errorf("zero Parser cannot parse built-in function: %v", err)
	}
	f := &Function{
		Name: "nothing", Params: []Type{ValueType}, Result: ValueType,
		Call: func([]any) any { return nil },
	}
	if err := zp.Register(f); err != nil {
		t.Fatal(err)
	}
	path := zp.MustParse(`$[?nothing(@) == 1]`)
	f.Params[0] = NodesType
	f.Call = func([]any) any { return Int(1) }
	doc := Array(Int(1), Int(2))
	if got := path.QueryValues(doc); len(got) != 0 {
		t.Errorf("registered function changed after Register: got %v", got)
	}
	if _, err := zp.Parse(`$[?nothing(1) == 1]`); err != nil {
		t.Errorf("Params of registered function changed after Register: %v", err)
	}

	bad := NewParser()
	if err := bad.Register(&Function{
		Name: "bad", Params: []Type{ValueType}, Result: LogicalType,
		Call: func([]any) any { return Int(1) },
	}); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "bad()") {
				t.Errorf("wrong result type: recover() = %v", r)
			}
		}()
		bad.MustParse(`$[?bad(@)]`).Query(doc)
	}()

	p := MustParse(`$[*]`)
	if v, ok := p.Get(Array(Int(1))); !ok || v.Float() != 1 {
		t.Errorf("Get = %v, %v", v, ok)
	}
	if _, ok := p.Get(doc); ok {
		t.Error("Get should fail for several nodes")
	}
	if got := Array(p.QueryValues(doc)...).String(); got != `[1,2]` {
		t.Errorf("QueryValues = %s", got)
	}
}

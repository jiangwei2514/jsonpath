package jsonpath

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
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
			if v.Kind() != KindString {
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

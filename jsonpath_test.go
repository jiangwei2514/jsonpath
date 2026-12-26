package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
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
		got := Array(nodeValues(mustNodes(MustParse(tt.query).Nodes(FromValue(doc)).Collect()))...)
		want, _ := ParseJSON([]byte(tt.want))
		if !got.Equal(want) {
			t.Errorf("%s\n got: %v\nwant: %v", tt.query, got, want)
		}
	}
	if n := len(mustNodes(MustParse(`$..*`).Nodes(FromValue(doc)).Collect())); n != 27 {
		t.Errorf("$..* returned %d nodes, want 27", n)
	}
}

func TestQueryValuesSingular(t *testing.T) {
	doc := mustParseJSON(t, []byte(`{"items":[{"id":1},{"id":null}],"empty":[],"scalar":42,"":true}`))
	for _, tt := range []struct {
		name, query, want string
	}{
		{"Root", `$`, "[" + doc.String() + "]"},
		{"Name", `$.scalar`, `[42]`},
		{"NameAndIndex", `$.items[0].id`, `[1]`},
		{"NegativeIndex", `$.items[-2].id`, `[1]`},
		{"Null", `$.items[-1].id`, `[null]`},
		{"EmptyName", `$['']`, `[true]`},
		{"MissingName", `$.missing`, `[]`},
		{"MissingIntermediate", `$.missing.id`, `[]`},
		{"MissingChild", `$.items[0].missing`, `[]`},
		{"IndexOutOfRange", `$.items[2].id`, `[]`},
		{"NegativeIndexOutOfRange", `$.items[-3].id`, `[]`},
		{"EmptyArray", `$.empty[-1]`, `[]`},
		{"IndexOnScalar", `$.scalar[0]`, `[]`},
		{"NameOnScalar", `$.scalar.id`, `[]`},
		{"NameOnNull", `$.items[1].id.x`, `[]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := MustParse(tt.query)
			if !p.IsSingular() {
				t.Fatalf("%s is not singular", tt.query)
			}
			want := nodeValues(mustNodes(p.Nodes(FromValue(doc)).Collect()))
			if got := mustResult(p.Values(FromValue(doc)).Collect()); !slices.Equal(got, want) || Array(got...).String() != tt.want {
				t.Fatalf("QueryValues(%s) = %s, want %s", tt.query, Array(got...).String(), tt.want)
			}
			for _, limit := range []int{0, 1, 2} {
				got := p.q.collectValues(doc, doc, limit)
				if !slices.Equal(got, want) || len(want) == 0 && got != nil {
					t.Errorf("collectValues(%s, %d) = %v, want %v", tt.query, limit, got, want)
				}
			}
			if got := mustResult(p.Values(FromValue(nil)).Collect()); got != nil {
				t.Errorf("QueryValues(nil) = %v, want nil", got)
			}
		})
	}
}

func TestSingularQueryWhitespace(t *testing.T) {
	for _, query := range []string{`$`, `$ [0]`, `$['a b']`, `$['a\tb']`, `$ .a [0]`, `$[-1]`} {
		if !MustParse(query).IsSingular() {
			t.Errorf("%q is not singular", query)
		}
	}
	for _, space := range []string{" ", "\t", "\r", "\n"} {
		for _, selector := range []string{"0", "-1", "'x'", `"a b"`} {
			for _, segment := range []string{"[" + space + selector + "]", "[" + selector + space + "]"} {
				query := "$" + segment
				p := MustParse(query)
				if p.IsSingular() {
					t.Errorf("%q is singular despite bracket whitespace", query)
				}
				for _, root := range []*Value{Array(Int(1)), Object(Member{"x", Int(1)}, Member{"a b", Int(2)})} {
					checkResultMatrix(t, p, []byte(root.String()), root)
				}
				for _, invalid := range []string{
					"$[?@" + segment + " == 1]",
					"$[?1 == @" + segment + "]",
					"$[?length(@" + segment + ") == 1]",
				} {
					var se *SyntaxError
					if _, err := Parse(invalid); !errors.As(err, &se) {
						t.Errorf("Parse(%q) = %v, want *SyntaxError", invalid, err)
					}
				}
				for _, valid := range []string{
					"$[?@" + segment + "]",
					"$[?count(@" + segment + ") == 1]",
					"$[?value(@" + segment + ") == 1]",
					"$[?@[?@" + segment + "] && @[0] == 1]",
				} {
					if _, err := Parse(valid); err != nil {
						t.Errorf("Parse(%q): %v", valid, err)
					}
				}
			}
		}
	}
}

func TestLocations(t *testing.T) {
	doc, _ := ParseJSON([]byte(`{"a":[{"x'\\y\u0001/~":1}]}`))
	nodes := mustNodes(MustParse(`$.a[0].*`).Nodes(FromValue(doc)).Collect())
	if len(nodes) != 1 {
		t.Fatalf("got %d nodes", len(nodes))
	}
	if got, want := nodes[0].NormalizedPath(), `$['a'][0]['x\'\\y\u0001/~']`; got != want {
		t.Errorf("Path() = %s, want %s", got, want)
	}
	if got, want := nodes[0].Pointer(), jsontext.Pointer("/a/0/x'\\y\x01~1~0"); got != want {
		t.Errorf("Pointer() = %q, want %q", got, want)
	}
	if got := mustNodes(MustParse(`$`).Nodes(FromValue(doc)).Collect())[0].NormalizedPath(); got != "$" {
		t.Errorf("root Path() = %s", got)
	}
}

// referencePath and referencePointer build the paths of a location the direct
// way: collect the steps, then append them from the root down. They are the
// reference for Node.NormalizedPath and Node.Pointer, which fill the buffer
// backwards to avoid the intermediate slice of steps.
func referencePath(l *location) string {
	if l == nil {
		return ""
	}
	var steps []*location
	for ; l.parent != nil; l = l.parent {
		steps = append(steps, l)
	}
	slices.Reverse(steps)
	b := []byte(l.text[:l.index])
	for _, s := range steps {
		if s.index == locNameIndex {
			b = appendNormalizedName(b, s.text)
		} else {
			b = append(b, '[')
			b = strconv.AppendInt(b, int64(s.index), 10)
			b = append(b, ']')
		}
	}
	return string(b)
}

func referencePointer(l *location) jsontext.Pointer {
	if l == nil {
		return ""
	}
	var steps []*location
	for ; l.parent != nil; l = l.parent {
		steps = append(steps, l)
	}
	slices.Reverse(steps)
	p := jsontext.Pointer(l.text[l.index:])
	for _, s := range steps {
		if s.index == locNameIndex {
			p = p.AppendToken(s.text)
		} else {
			p = p.AppendToken(strconv.Itoa(s.index))
		}
	}
	return p
}

func TestLocationTracking(t *testing.T) {
	var a locArena
	var untracked *location
	if untracked.child(nil, "") != nil || untracked.elem(nil, 0) != nil {
		t.Fatal("untracked parent created a location")
	}
	for _, tt := range []struct {
		loc           *location
		path, pointer string
	}{
		{nil, "", ""},
		{rootLocation, "$", ""},
		{rootLocation.child(&a, ""), "$['']", "/"},
		{rootLocation.elem(&a, 0), "$[0]", "/0"},
		{rootLocation.elem(&a, math.MaxInt), "$[" + strconv.Itoa(math.MaxInt) + "]", "/" + strconv.Itoa(math.MaxInt)},
	} {
		n := Node{loc: tt.loc}
		if got := n.NormalizedPath(); got != tt.path {
			t.Errorf("NormalizedPath = %q, want %q", got, tt.path)
		}
		if got := string(n.Pointer()); got != tt.pointer {
			t.Errorf("Pointer = %q, want %q", got, tt.pointer)
		}
	}
}

func TestLocationConcurrent(t *testing.T) {
	elems := make([]*Value, 500)
	for i := range elems {
		elems[i] = Object(Member{"b", Int(int64(i))})
	}
	doc := Object(Member{"a'~/", Array(elems...)})
	p := MustParse(`$['a\'~/'][*].b`)
	retained := mustNodes(p.Nodes(FromValue(doc)).Collect())
	if len(retained) != len(elems) {
		t.Fatalf("got %d nodes, want %d", len(retained), len(elems))
	}
	runtime.GC()
	check := func(t *testing.T, nodes []Node) {
		t.Helper()
		if len(nodes) != len(elems) {
			t.Fatalf("got %d nodes, want %d", len(nodes), len(elems))
		}
		for i, n := range nodes {
			wantPath := fmt.Sprintf(`$['a\'~/'][%d]['b']`, i)
			wantPointer := jsontext.Pointer(fmt.Sprintf("/a'~0~1/%d/b", i))
			if path, pointer := n.NormalizedPath(), n.Pointer(); path != wantPath || pointer != wantPointer {
				t.Fatalf("location[%d] = (%q, %q), want (%q, %q)", i, path, pointer, wantPath, wantPointer)
			}
		}
	}
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			for range 10 {
				check(t, mustNodes(p.Nodes(FromValue(doc)).Collect()))
				check(t, retained)
			}
		})
	}
}

func TestLocationTokens(t *testing.T) {
	names := []string{"", "héllo", "𝄞", "a\xe2\x82\xffb", "\xed\xa0\x80", strings.Repeat("it's~/\n𝄞", 32)}
	for i := range 256 {
		names = append(names, string([]byte{byte(i)}), string([]byte{0xe2, byte(i), 0xac}))
	}
	for _, name := range names {
		got := appendPointerToken(nil, name)
		want := jsontext.Pointer("").AppendToken(name)
		if string(got) != string(want) || len(got) != pointerTokenLen(name) {
			t.Errorf("Pointer token(%q) = %q (%d), want %q (%d)", name, got, pointerTokenLen(name), want, len(want))
		}
		if got := appendNormalizedName(nil, name); len(got) != normalizedNameLen(name) {
			t.Errorf("Normalized name(%q) has length %d, want %d", name, len(got), normalizedNameLen(name))
		}
	}
}

func TestPathBufferFallback(t *testing.T) {
	var arena locArena
	locs := []*location{nil, rootLocation, MustParse(`$.a[0]`).q.staticLoc()}
	names := []string{"", "a", "it's~/\n𝄞", "a\xffb", strings.Repeat("member", 64), strings.Repeat("\\'\x00", 200)}
	for _, name := range names {
		locs = append(locs, rootLocation.child(&arena, name).elem(&arena, 123456789))
	}
	deep := MustParse("$" + strings.Repeat(".a", 100) + ".*").q.prefixLoc()
	for i := range 300 {
		deep = deep.child(&arena, names[i%len(names)]).elem(&arena, i)
		if i%20 == 0 {
			locs = append(locs, deep)
		}
	}
	for _, loc := range locs {
		n := Node{loc: loc}
		if got, want := n.NormalizedPath(), referencePath(loc); got != want {
			t.Fatalf("NormalizedPath = %q, want %q", got, want)
		}
		if got, want := n.Pointer(), referencePointer(loc); got != want {
			t.Fatalf("Pointer = %q, want %q", got, want)
		}
		if allocs := testing.AllocsPerRun(10, func() {
			_ = n.NormalizedPath()
			_ = n.Pointer()
		}); allocs > 4 {
			t.Fatalf("formatting allocated %v times, want at most 4", allocs)
		}
	}
}

// TestStaticLocations checks the paths that the parser builds once (see
// staticLocations), for a whole query and for the prefix of a query, against
// the paths the walker builds for the same nodes: each reference query adds a
// selector that selects nothing to every segment, which defeats staticStep.
func TestStaticLocations(t *testing.T) {
	names := []string{
		"", "a", "it's", `a\b`, "a\tb", "a\x00b", "a\x1fb", "~", "/", "a~b/c", "héllo", "𝄞",
	}
	for _, name := range names {
		lit := string(appendNormalizedName(nil, name)) // ['...']
		lit = lit[1 : len(lit)-1]
		doc := Object(Member{name, Array(Object(Member{name, newInt(1)}))})
		for _, tt := range []struct {
			query, ref string
			whole      bool
		}{
			{"$[" + lit + "][0][" + lit + "]", "$[" + lit + ",'no such'][0,9][" + lit + ",'no such']", true},
			{"$[" + lit + "][0].*", "$[" + lit + ",'no such'][0,9].*", false},
		} {
			p, ref := MustParse(tt.query), MustParse(tt.ref)
			if whole := p.q.staticLoc() != nil; whole != tt.whole || !whole && p.q.prefixLen != 2 {
				t.Fatalf("%s: staticLoc = %v, prefixLen = %d", tt.query, p.q.staticLoc(), p.q.prefixLen)
			}
			if ref.q.staticLoc() != nil || ref.q.prefixLen != 0 {
				t.Fatalf("%s: reference query has static locations", tt.ref)
			}
			got, want := mustNodes(p.Nodes(FromValue(doc)).Collect()), mustNodes(ref.Nodes(FromValue(doc)).Collect())
			if len(got) != 1 || len(want) != 1 {
				t.Fatalf("%s: got %d nodes, reference %d", tt.query, len(got), len(want))
			}
			if g, w := got[0].NormalizedPath(), want[0].NormalizedPath(); g != w {
				t.Errorf("%s: NormalizedPath = %q, want %q", tt.query, g, w)
			}
			if g, w := got[0].Pointer(), want[0].Pointer(); g != w {
				t.Errorf("%s: Pointer = %q, want %q", tt.query, g, w)
			}
		}
	}
}

func TestObjectUTF8Names(t *testing.T) {
	for _, name := range []string{"\xff", "a\xffb", "\xc0\xaf", "\xed\xa0\x80", "\xf4\x90\x80\x80", "\xe2\x82", "a\xe2\x82\xffb"} {
		t.Run(fmt.Sprintf("%x", name), func(t *testing.T) {
			built := Object(Member{name, String(name)}, Member{"\ufffd", Int(2)})
			if m := built.Members()[0]; !utf8.ValidString(m.Name) || !utf8.ValidString(m.Value.text()) {
				t.Errorf("Object/String kept invalid UTF-8: %q, %q", m.Name, m.Value.text())
			}
			data := []byte("{\"" + name + "\":\"" + name + "\"}")
			for _, parse := range []func([]byte, ...jsontext.Options) (*Value, error){
				ParseJSON,
				func(data []byte, opts ...jsontext.Options) (*Value, error) {
					return ReadJSON(bytes.NewReader(data), opts...)
				},
			} {
				if _, err := parse(data); err == nil {
					t.Error("default decoding accepted an invalid UTF-8 name")
				}
				root, err := parse(data, jsontext.AllowInvalidUTF8(true))
				if err != nil {
					t.Fatal(err)
				}
				if g, w := built.Members()[0], root.Members()[0]; g.Name != w.Name || g.Value.text() != w.Value.text() {
					t.Errorf("Object/String = %q: %q, decoding = %q: %q", g.Name, g.Value.text(), w.Name, w.Value.text())
				}
				n := mustNodes(MustParse(`$.*`).Nodes(FromValue(root)).Collect())[0]
				if !utf8.ValidString(n.NormalizedPath()) || !utf8.ValidString(string(n.Pointer())) {
					t.Error("permissive decoding produced an invalid location")
				}
				selected := mustNodes(MustParse(n.NormalizedPath()).Nodes(FromValue(root)).Collect())
				if len(selected) != 1 || selected[0].Value != n.Value || selected[0].Pointer() != n.Pointer() {
					t.Error("normalized location does not reselect its node")
				}
			}
		})
	}
}

// TestPaths checks NormalizedPath and Pointer for names that need escaping and
// for deeply nested nodes, against the direct construction of the same paths.
func TestPaths(t *testing.T) {
	names := []string{
		"", "a", "a b", "it's", `a\b`, `a"b`, "a\tb", "a\nb", "a\rb", "a\bb", "a\fb",
		"a\x00b", "a\x1fb", "~", "/", "~/", "a~b/c", "héllo", "日本語", "𝄞",
		"\ufffd", "a\ufffdb", "\u0378", "\U0010ffff",
		strings.Repeat("member", 64), strings.Repeat("it's~/\n𝄞", 32),
	}
	for i := range 0x20 {
		names = append(names, "a"+string(rune(i))+"𝄞~/'\\z")
	}
	for _, size := range []int{pathBufferSize - 5, pathBufferSize - 4, pathBufferSize - 1, pathBufferSize} {
		names = append(names, strings.Repeat("a", size))
	}
	for _, name := range names {
		root := Object(Member{name, newInt(1)})
		n := mustNodes(MustParse(`$.*`).Nodes(FromValue(root)).Collect())[0]
		p, err := Parse(n.NormalizedPath())
		if err != nil {
			t.Fatalf("NormalizedPath(%q) is not parseable: %v", name, err)
		}
		selected := mustNodes(p.Nodes(FromValue(root)).Collect())
		if len(selected) != 1 || selected[0].Value != n.Value || selected[0].Pointer() != n.Pointer() {
			t.Fatalf("NormalizedPath(%q) does not reselect its node", name)
		}
		if got, want := n.NormalizedPath(), referencePath(n.loc); got != want {
			t.Errorf("NormalizedPath(%q) = %q, want %q", name, got, want)
		}
		if got, want := n.Pointer(), referencePointer(n.loc); got != want {
			t.Errorf("Pointer(%q) = %q, want %q", name, got, want)
		}
	}

	doc := mustParseJSON(t, []byte(`{"a":[{"b~c":[{"d/e":1},{"it's":[[]]}]}],"\u0001x":{"\ud83d\ude00":true}}`))
	for _, n := range mustNodes(MustParse(`$..*`).Nodes(FromValue(doc)).Collect()) {
		if got, want := n.NormalizedPath(), referencePath(n.loc); got != want {
			t.Errorf("NormalizedPath = %q, want %q", got, want)
		}
		if got, want := n.Pointer(), referencePointer(n.loc); got != want {
			t.Errorf("Pointer = %q, want %q", got, want)
		}
	}

	// The location of a node points into a chunk of locations (see locArena),
	// and its parents may live in earlier chunks: the paths must be the same
	// as the ones built from the chain.
	elems := make([]*Value, 500)
	for i := range elems {
		elems[i] = Object(Member{"a", Array(newInt(int64(i)), Object(Member{"b", newInt(1)}))})
	}
	nodes := mustNodes(MustParse(`$[*].a[1].b`).Nodes(FromValue(Array(elems...))).Collect())
	if len(nodes) != len(elems) {
		t.Fatalf("got %d nodes, want %d", len(nodes), len(elems))
	}
	for _, n := range nodes {
		if got, want := n.NormalizedPath(), referencePath(n.loc); got != want {
			t.Errorf("NormalizedPath = %q, want %q", got, want)
		}
		if got, want := n.Pointer(), referencePointer(n.loc); got != want {
			t.Errorf("Pointer = %q, want %q", got, want)
		}
	}

	// A descendant segment creates the locations of its results only, when a
	// node is emitted (see walker.lazy): a path must still be the same as the
	// one of the same node selected without a descendant segment.
	deep := mustParseJSON(t, []byte(`{"a":{"b":{"c":[1,2,{"d":3,"e":[{"d":4}]}]}}}`))
	lazy := mustNodes(MustParse(`$..d`).Nodes(FromValue(deep)).Collect())
	if len(lazy) != 2 {
		t.Fatalf("$..d returned %d nodes, want 2", len(lazy))
	}
	for _, n := range lazy {
		if got, want := n.NormalizedPath(), referencePath(n.loc); got != want {
			t.Errorf("NormalizedPath = %q, want %q", got, want)
		}
		if got, want := n.Pointer(), referencePointer(n.loc); got != want {
			t.Errorf("Pointer = %q, want %q", got, want)
		}
	}
	eager := mustNodes(MustParse(`$.a.b.c[2].d`).Nodes(FromValue(deep)).Collect())
	if len(eager) != 1 {
		t.Fatalf("$.a.b.c[2].d returned %d nodes, want 1", len(eager))
	}
	if got, want := lazy[0].NormalizedPath(), eager[0].NormalizedPath(); got != want {
		t.Errorf("descendant segment path = %q, want %q", got, want)
	}
}

// TestStaticPaths checks the paths of the nodes selected by a query whose path
// is built by the parser (only names and non-negative indexes), by comparing
// them with the paths the evaluator builds for the same node when the query is
// made non-singular by a descendant segment.
func TestStaticPaths(t *testing.T) {
	doc := mustParseJSON(t, []byte(`{"a":[{"x'\\y\u0001/~":[{"it's":[{"~/":1}]}]}]}`))
	for _, tt := range []struct{ static, walked string }{
		{`$.a[0]`, `$..a[0]`},
		{`$.a[0]['x\'\\y\u0001/~']`, `$..a[0]['x\'\\y\u0001/~']`},
		{
			`$.a[0]['x\'\\y\u0001/~'][0]["it's"][0]['~/']`,
			`$..a[0]['x\'\\y\u0001/~'][0]["it's"][0]['~/']`,
		},
	} {
		static, walked := mustNodes(MustParse(tt.static).Nodes(FromValue(doc)).Collect()), mustNodes(MustParse(tt.walked).Nodes(FromValue(doc)).Collect())
		if len(static) != 1 || len(walked) != 1 {
			t.Fatalf("%s: got %d and %d nodes", tt.static, len(static), len(walked))
		}
		if !static[0].Value.Equal(walked[0].Value) {
			t.Errorf("%s: value = %v, want %v", tt.static, static[0].Value, walked[0].Value)
		}
		if got, want := static[0].NormalizedPath(), walked[0].NormalizedPath(); got != want {
			t.Errorf("%s: NormalizedPath = %q, want %q", tt.static, got, want)
		}
		if got, want := static[0].Pointer(), walked[0].Pointer(); got != want {
			t.Errorf("%s: Pointer = %q, want %q", tt.static, got, want)
		}
	}

	// A negative index is resolved against the length of the array, so its path
	// depends on the document and is not precomputed.
	array := mustParseJSON(t, []byte(`{"a":[1,2,3]}`))
	if got, want := mustNodes(MustParse(`$.a[-1]`).Nodes(FromValue(array)).Collect())[0].NormalizedPath(), `$['a'][2]`; got != want {
		t.Errorf("negative index: NormalizedPath = %q, want %q", got, want)
	}

	// Selecting nothing is not an error, and yields no node.
	if got := mustNodes(MustParse(`$.a[0].missing`).Nodes(FromValue(doc)).Collect()); len(got) != 0 {
		t.Errorf("got %d nodes, want 0", len(got))
	}

	// The path is built once, by the parser: evaluating the query allocates
	// only the nodelist.
	p := MustParse(`$.a[0]['x\'\\y\u0001/~'][0]["it's"][0]['~/']`)
	if n := testing.AllocsPerRun(100, func() { p.Nodes(FromValue(doc)).Collect() }); n > 1 {
		t.Errorf("Query allocated %v times, want at most 1", n)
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

// TestParseNestingLimit checks that each way of nesting filter expressions is
// accepted up to maxNesting levels, evaluates there, and is a *SyntaxError one
// level deeper, instead of growing the stack until the process dies.
func TestParseNestingLimit(t *testing.T) {
	root, err := ParseJSON([]byte(`[{"a":1}]`))
	if err != nil {
		t.Fatal(err)
	}
	// Each query nests n+1 levels: the filter itself and n inside it.
	for _, tt := range []struct {
		name  string
		query func(n int) string
	}{
		{"Paren", func(n int) string {
			return "$[?" + strings.Repeat("(", n) + "@.a" + strings.Repeat(")", n) + "]"
		}},
		{"NotParen", func(n int) string {
			return "$[?" + strings.Repeat("!(", n) + "@.b" + strings.Repeat(")", n) + "]"
		}},
		{"Filter", func(n int) string {
			return "$[?" + strings.Repeat("@[?", n) + "@" + strings.Repeat("]", n) + "]"
		}},
		{"Function", func(n int) string {
			return "$[?" + strings.Repeat("length(", n) + "@.a" + strings.Repeat(")", n) + " == 1]"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse(tt.query(maxNesting - 1))
			if err != nil {
				t.Fatalf("at the limit: %v", err)
			}
			p.Nodes(FromValue(root)).Collect()
			for _, n := range []int{maxNesting, 2_000_000} {
				q := tt.query(n)
				_, err := Parse(q)
				var se *SyntaxError
				if !errors.As(err, &se) || !strings.Contains(se.Msg, "nested") {
					t.Fatalf("n = %d: error = %v, want a nesting *SyntaxError", n, err)
				}
				if len(err.Error()) > 200 {
					t.Errorf("n = %d: error message is %d bytes long", n, len(err.Error()))
				}
			}
		})
	}
}

// TestSyntaxErrorMessage checks that Error shows a short query in full and
// only the part of a long one around the offset, cut on rune boundaries.
func TestSyntaxErrorMessage(t *testing.T) {
	_, err := Parse(`$[01]`)
	if got, want := err.Error(), `jsonpath: leading zeros are not allowed at offset 2 in "$[01]"`; got != want {
		t.Errorf("short query: %s, want %s", got, want)
	}
	long := "$['" + strings.Repeat("é", 100) + "'] x" + strings.Repeat("é", 100)
	_, err = Parse(long)
	var se *SyntaxError
	if !errors.As(err, &se) || se.Query != long {
		t.Fatalf("long query: error = %v", err)
	}
	msg := err.Error()
	prefix := fmt.Sprintf("jsonpath: %s at offset %d in ...\"", se.Msg, se.Offset)
	if !strings.HasPrefix(msg, prefix) || !strings.HasSuffix(msg, `"...`) || !strings.Contains(msg, "'] x") {
		t.Errorf("long query: %s", msg)
	}
	if !utf8.ValidString(msg) || strings.Contains(msg, `\x`) || len(msg) > 200 {
		t.Errorf("long query: excerpt not cut on rune boundaries or too long: %s", msg)
	}
}

func TestSyntaxErrorMessageBoundaries(t *testing.T) {
	for _, q := range []string{
		strings.Repeat("\x80", 65),
		strings.Repeat("\x80", 256),
		strings.Repeat("a", 100) + strings.Repeat("\x80", 100),
		strings.Repeat("\xe2\x82", 100),
		strings.Repeat("😀", 100),
	} {
		if !utf8.ValidString(q) {
			_, err := Parse(q)
			var se *SyntaxError
			if !errors.As(err, &se) || se.Query != q || se.Offset != 0 {
				t.Fatalf("invalid UTF-8: error = %T, want *SyntaxError at offset 0", err)
			}
			if msg := err.Error(); !strings.Contains(msg, "query is not valid UTF-8") {
				t.Errorf("invalid UTF-8: message = %q", msg)
			}
		}
		for _, off := range []int{-1, 0, 1, 31, 32, 33, len(q) / 2, len(q) - 1, len(q), len(q) + 1} {
			se := &SyntaxError{Query: q, Offset: off, Msg: "invalid query"}
			msg := se.Error()
			prefix := fmt.Sprintf("jsonpath: invalid query at offset %d in ", off)
			if !strings.HasPrefix(msg, prefix) || !utf8.ValidString(msg) || len(msg) > 350 {
				t.Errorf("offset %d: invalid or oversized message = %q", off, msg)
			}
			if utf8.ValidString(q) && strings.Contains(msg, `\x`) {
				t.Errorf("offset %d: excerpt splits a rune: %q", off, msg)
			}
			if q == strings.Repeat("\x80", len(q)) && !strings.Contains(msg, `\x80`) {
				t.Errorf("offset %d: excerpt lost invalid bytes: %q", off, msg)
			}
		}
	}
}

func TestCustomFunction(t *testing.T) {
	p := NewParser()
	err := p.Register(&Function[*Value]{
		Name:   "upper",
		Params: []Type{ValueType},
		Func: func(args Args) *Value {
			v := args.Value(0)
			if v.Kind() != jsontext.KindString {
				return nil
			}
			return String(strings.ToUpper(v.text()))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(&Function[*Value]{Name: "Bad", Func: func(Args) *Value { return nil }}); err == nil {
		t.Error("Register accepted invalid function name")
	}
	path, err := p.Parse(`$[?upper(@.name) == 'BOB'].id`)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := path.Nodes(FromJSON([]byte(`[{"name":"alice","id":1},{"name":"bob","id":2}]`))).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if got := Array(nodeValues(nodes)...).String(); got != `[2]` {
		t.Errorf("got %s", got)
	}
	if _, err := Parse(`$[?upper(@.name)]`); err == nil {
		t.Error("default parser accepted unknown function")
	}
}

func TestFunctionResultTypes(t *testing.T) {
	p := NewParser()
	if err := p.Register(&Function[*Value]{
		Name: "identity", Params: []Type{ValueType},
		Func: func(a Args) *Value { return a.Value(0) },
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Register(&Function[bool]{
		Name: "not", Params: []Type{LogicalType},
		Func: func(a Args) bool { return !a.Logical(0) },
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Register(&Function[[]Node]{
		Name: "nodes", Params: []Type{NodesType},
		Func: func(a Args) []Node { return a.Nodes(0) },
	}); err != nil {
		t.Fatal(err)
	}
	type nodeSlice = []Node
	if err := p.Register(&Function[nodeSlice]{
		Name: "nodes_alias", Params: []Type{NodesType},
		Func: func(a Args) nodeSlice { return a.Nodes(0) },
	}); err != nil {
		t.Fatal(err)
	}
	input := `[{"value":1},{"value":null},{}]`
	doc := mustParseJSON(t, []byte(input))
	for _, tt := range []struct {
		query string
		want  int
	}{
		{`$[?identity(@.value) == 1]`, 1},
		{`$[?identity(@.missing) == value(@.missing)]`, 3},
		{`$[?not(@.value)]`, 1},
		{`$[?not(not(@.value))]`, 2},
		{`$[?nodes(@.value)]`, 2},
		{`$[?nodes_alias(@.value)]`, 2},
		{`$[?count(nodes_alias(@.missing)) == 0]`, 3},
		{`$[?value(nodes_alias(@.value)) == 1]`, 1},
		{`$[?count(nodes(@.missing)) == 0]`, 3},
		{`$[?identity(value(nodes(@.value))) == 1 && not(not(nodes(@.value)))]`, 1},
	} {
		t.Run(tt.query, func(t *testing.T) {
			path := p.MustParse(tt.query)
			if got := len(mustResult(path.Values(FromValue(doc)).Collect())); got != tt.want {
				t.Errorf("QueryValues selected %d nodes, want %d", got, tt.want)
			}
			if nodes, err := path.Nodes(FromJSON([]byte(input))).Collect(); err != nil || len(nodes) != tt.want {
				t.Errorf("QueryJSON selected %d nodes, error = %v, want %d", len(nodes), err, tt.want)
			}
			if nodes, err := collect(t, path.Nodes(FromReader(strings.NewReader(input))).All()); err != nil || len(nodes) != tt.want {
				t.Errorf("Stream selected %d nodes, error = %v, want %d", len(nodes), err, tt.want)
			}
		})
	}
	for _, query := range []string{
		`$[?identity(@.value)]`,
		`$[?not(@.value) == true]`,
		`$[?nodes(@.value) == 1]`,
		`$[?nodes(identity(@.value))]`,
	} {
		if _, err := p.Parse(query); err == nil {
			t.Errorf("Parse(%s) accepted incompatible function types", query)
		}
	}
	for name, register := range map[string]func() error{
		"nil value":     func() error { return p.Register[*Value](nil) },
		"nil nodes":     func() error { return p.Register[[]Node](nil) },
		"no value impl": func() error { return p.Register(&Function[*Value]{Name: "bad"}) },
		"no nodes impl": func() error { return p.Register(&Function[[]Node]{Name: "bad"}) },
	} {
		if err := register(); err == nil {
			t.Errorf("Register(%s) succeeded, want error", name)
		}
	}

	old := p.MustParse(`$[?identity(@.value) == 1]`)
	if err := p.Register(&Function[bool]{
		Name: "identity", Params: []Type{ValueType},
		Func: func(a Args) bool { return a.Value(0) != nil },
	}); err != nil {
		t.Fatal(err)
	}
	if got := len(mustResult(old.Values(FromValue(doc)).Collect())); got != 1 {
		t.Errorf("old path selected %d nodes after changing the result type, want 1", got)
	}
	if got := len(mustResult(p.MustParse(`$[?identity(@.value)]`).Values(FromValue(doc)).Collect())); got != 2 {
		t.Errorf("new path selected %d nodes after changing the result type, want 2", got)
	}
}

func TestFunctionReregister(t *testing.T) {
	for _, tt := range []struct {
		name, function, query, input string
		params                       []Type
		before                       int
	}{
		{"custom", "accept", `$[?accept(@)]`, `[1,2]`, []Type{ValueType}, 0},
		{"builtin/literal", "match", `$[?match(@, 'a.c')]`, `["abc","a.c","x"]`, []Type{ValueType, ValueType}, 2},
		{"builtin/dynamic", "match", `$[?match(@.s, @.p)]`, `[{"s":"abc","p":"a.c"},{"s":"xyz","p":"a.c"}]`, []Type{ValueType, ValueType}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := NewParser()
			if tt.function == "accept" {
				if err := p.Register(&Function[bool]{
					Name: tt.function, Params: tt.params,
					Func: func(Args) bool { return false },
				}); err != nil {
					t.Fatal(err)
				}
			}
			old := p.MustParse(tt.query)
			if err := p.Register(&Function[bool]{
				Name: tt.function, Params: tt.params,
				Func: func(Args) bool { return true },
			}); err != nil {
				t.Fatal(err)
			}
			current := p.MustParse(tt.query)
			doc := mustParseJSON(t, []byte(tt.input))
			for _, tc := range []struct {
				name string
				path *Path
				want int
			}{
				{"old", old, tt.before},
				{"new", current, doc.Len()},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					if got := len(mustResult(tc.path.Values(FromValue(doc)).Collect())); got != tc.want {
						t.Errorf("QueryValues selected %d nodes, want %d", got, tc.want)
					}
					if nodes, err := tc.path.Nodes(FromJSON([]byte(tt.input))).Collect(); err != nil || len(nodes) != tc.want {
						t.Errorf("QueryJSON selected %d nodes, error = %v, want %d", len(nodes), err, tc.want)
					}
					if nodes, err := collect(t, tc.path.Nodes(FromReader(strings.NewReader(tt.input))).All()); err != nil || len(nodes) != tc.want {
						t.Errorf("Stream selected %d nodes, error = %v, want %d", len(nodes), err, tc.want)
					}
					parsed, err := p.Parse(tt.query)
					if err != nil {
						t.Fatal(err)
					}
					if got := len(mustResult(parsed.Values(FromValue(doc)).Collect())); got != doc.Len() {
						t.Errorf("Parse after Register selected %d nodes, want %d", got, doc.Len())
					}
				})
			}
		})
	}
}

// TestFunctionNodesType covers function extensions with a NodesType result:
// as a test expression, as an argument of count() and value(), and as the
// source of the nodes passed to a function.
func TestFunctionNodesType(t *testing.T) {
	p := NewParser()
	if err := p.Register(&Function[[]Node]{
		Name:   "twice",
		Params: []Type{NodesType},
		Func: func(args Args) []Node {
			l := args.Nodes(0)
			return append(l, l...) // every node twice
		},
	}); err != nil {
		t.Fatal(err)
	}
	doc := mustParseJSON(t, []byte(`[10,20]`))
	for _, tt := range []struct {
		query string
		want  int
	}{
		{`$[?twice(@)]`, 2},              // funcExistsExpr: non-empty nodelist
		{`$[?count(twice(@)) == 2]`, 2},  // NodesType result as count() argument
		{`$[?count(twice(@)) == 4]`, 0},  //
		{`$[?value(@) == 10]`, 1},        // query as value() argument: one node
		{`$[?value(twice(@)) == 10]`, 0}, // two nodes: Nothing
	} {
		if got := len(mustResult(p.MustParse(tt.query).Values(FromValue(doc)).Collect())); got != tt.want {
			t.Errorf("%s selected %d nodes, want %d", tt.query, got, tt.want)
		}
	}
}

// TestMatchPattern covers match() and search() with a literal pattern, which
// is compiled at parse time, and with a pattern computed at run time.
func TestMatchPattern(t *testing.T) {
	doc := mustParseJSON(t, []byte(`["abc","a.c","x"]`))
	for _, tt := range []struct {
		query string
		want  string
	}{
		{`$[?match(@, 'a.c')]`, `["abc","a.c"]`},
		{`$[?search(@, 'b')]`, `["abc"]`},
		{`$[?match(@, '(')]`, `[]`}, // invalid I-Regexp never matches
		{`$[?search(@, '\\d')]`, `[]`},
	} {
		if got := Array(mustResult(MustParse(tt.query).Values(FromValue(doc)).Collect())...).String(); got != tt.want {
			t.Errorf("%s = %s, want %s", tt.query, got, tt.want)
		}
	}
	// A pattern that is not a literal goes through the regular expression
	// cache on every evaluation.
	rows := mustParseJSON(t, []byte(`[{"s":"abc","p":"a.c"},{"s":"xyz","p":"a.c"}]`))
	if got := Array(mustResult(MustParse(`$[?match(@.s, @.p)]`).Values(FromValue(rows)).Collect())...).String(); got != `[{"s":"abc","p":"a.c"}]` {
		t.Errorf("dynamic pattern = %s", got)
	}
	if got := Array(mustResult(MustParse(`$[?search(@.s, @.p)]`).Values(FromValue(rows)).Collect())...).String(); got != `[{"s":"abc","p":"a.c"}]` {
		t.Errorf("dynamic search pattern = %s", got)
	}

	// Replacing a built-in function with a function extension turns the
	// specialized evaluation off.
	p := NewParser()
	if err := p.Register(&Function[bool]{
		Name: "match", Params: []Type{ValueType, ValueType},
		Func: func(Args) bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	if got := len(mustResult(p.MustParse(`$[?match(@, 'a.c')]`).Values(FromValue(doc)).Collect())); got != 3 {
		t.Errorf("registered match() selected %d nodes, want 3", got)
	}
}

// TestEarlyStop checks that evaluation stops as soon as enough results are
// found: filters are counted with a function extension that is always true.
func TestEarlyStop(t *testing.T) {
	calls := 0
	p := NewParser()
	if err := p.Register(&Function[bool]{
		Name: "seen", Params: []Type{ValueType},
		Func: func(Args) bool { calls++; return true },
	}); err != nil {
		t.Fatal(err)
	}
	doc := mustParseJSON(t, []byte(`{"a":[[1,2,3],[4,5,6],[7,8,9]],"b":[[[1,2],[3]]]}`))
	data := []byte(doc.String())

	for _, tt := range []struct {
		name  string
		query string
		run   func(*Path)
		calls int
	}{
		{"Query", `$.a[*][?seen(@)]`, func(q *Path) { q.Nodes(FromValue(doc)).Collect() }, 9},
		{"QueryFirst", `$.a[*][?seen(@)]`, func(q *Path) { q.Values(FromValue(doc)).First() }, 1},
		{"QueryOne", `$.a[*][?seen(@)]`, func(q *Path) { q.Values(FromValue(doc)).One() }, 2},
		{"QueryOne/descendant", `$..[?seen(@)]`, func(q *Path) { q.Values(FromValue(doc)).One() }, 2},
		// The existence test of the outer filter stops at the first inner
		// match, so each of the 3 rows is tested once.
		{"exists", `$.a[?@[?seen(@)]]`, func(q *Path) { q.Nodes(FromValue(doc)).Collect() }, 3},
		{"Stream/remainder", `$.b..[?seen(@)]`, func(q *Path) {
			for range q.Nodes(FromReader(bytes.NewReader(data))).All() {
				break
			}
		}, 1},
	} {
		calls = 0
		tt.run(p.MustParse(tt.query))
		if calls != tt.calls {
			t.Errorf("%s: %s evaluated the filter %d times, want %d", tt.name, tt.query, calls, tt.calls)
		}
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
		{`\^`, "^", true, true},
		{`[$]`, "$", true, true},
		{`\^[$]`, "^$", true, true},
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
	for _, bad := range []string{`\d`, `\w`, `a**`, `a*?`, `(?:a)`, `[]`, `[a-b-c]`, `\p{Xx}`, `(a`, `a)`, `a{3,2}`, `\b`, `a{1001}`, `a{0,1001}`, `a{99999999999999999999}`} {
		if _, err := compileIRegexp(bad, true); err == nil {
			t.Errorf("compileIRegexp(%q) succeeded, want error", bad)
		}
	}
	for _, pat := range []string{`a{1000}`, `a{1000,}`} {
		re, err := compileIRegexp(pat, true)
		if err != nil || !re.MatchString(strings.Repeat("a", 1000)) {
			t.Errorf("compileIRegexp(%s) = %v, %v", pat, re, err)
		}
	}
}

func TestIRegexpQueryRegressions(t *testing.T) {
	inputs := []string{"", "a", "aa", "aaa", "a{01}", "xay", "abab", "\u0378", "a\u0378", "\n", "\ue000", "\U0010ffff", strings.Repeat("a", 1000)}
	for _, tt := range []struct {
		pattern, canonical string
	}{
		{`a{01}`, `a{1}`},
		{`a{000}`, `a{0}`},
		{`a{1,02}`, `a{1,2}`},
		{`a{00,02}`, `a{0,2}`},
		{`a{001,}`, `a{1,}`},
		{`(ab){02}`, `(ab){2}`},
		{`a{00001000}`, `a{1000}`},
		{`a{00001000,}`, `a{1000,}`},
		{`\p{Cn}`, `\p{Cn}`},
		{`[\p{Cn}]`, `\p{Cn}`},
		{`[a\p{Cn}]`, `[a\p{Cn}]`},
		{`[\p{Cn}a]`, `[\p{Cn}a]`},
		{`[^\p{Cn}]`, `\P{Cn}`},
		{`[\P{Cn}]`, `\P{Cn}`},
		{`[^\P{Cn}]`, `\p{Cn}`},
		{`\p{C}`, `\p{C}`},
		{`[\p{C}]`, `\p{C}`},
		{`[\P{C}]`, `\P{C}`},
		{`[\p{Cn}\P{Cn}]`, `[\p{Cn}\P{Cn}]`},
	} {
		for _, full := range []bool{true, false} {
			name, pattern := "search", "(?:"+tt.canonical+")"
			if full {
				name, pattern = "match", `\A(?:`+tt.canonical+`)\z`
			}
			t.Run(name+"/"+tt.pattern, func(t *testing.T) {
				ref := regexp.MustCompile(pattern)
				re, err := compileIRegexp(tt.pattern, full)
				if err != nil {
					t.Fatal(err)
				}
				var values, objects, want []*Value
				for _, input := range inputs {
					v := String(input)
					values = append(values, v)
					objects = append(objects, Object(Member{"s", v}, Member{"p", String(tt.pattern)}))
					matched := ref.MatchString(input)
					if got := re.MatchString(input); got != matched {
						t.Errorf("%q on %q = %t, want %t", tt.pattern, input, got, matched)
					}
					if matched {
						want = append(want, v)
					}
				}
				for _, tc := range []struct {
					query string
					root  *Value
				}{
					{fmt.Sprintf("$[?%s(@, %s)]", name, strconv.Quote(tt.pattern)), Array(values...)},
					{fmt.Sprintf("$[?%s(@.s, @.p)].s", name), Array(objects...)},
				} {
					p := MustParse(tc.query)
					got := mustResult(p.Values(FromValue(tc.root)).Collect())
					if !Array(got...).Equal(Array(want...)) {
						t.Fatalf("%s = %v, want %v", tc.query, got, want)
					}
					checkResultMatrix(t, p, []byte(tc.root.String()), tc.root)
				}
			})
		}
	}
}

// TestIRegexpNesting checks that the translator bounds its recursion: a pattern
// comes from the query or from the document, and without a bound a deeply
// nested one would overflow the stack, which cannot be recovered.
func TestIRegexpNesting(t *testing.T) {
	const n = 100000
	deep := strings.Repeat("(", n) + "a" + strings.Repeat(")", n)

	if _, err := compileIRegexp(deep, true); err == nil || !strings.Contains(err.Error(), "nested") {
		t.Fatalf("compileIRegexp(deep) = %v, want a nesting error", err)
	}
	// A literal pattern is compiled by Parse: it must not crash, and the
	// pattern cannot match anything once it is rejected.
	p, err := Parse(`$[?match(@, '` + deep + `')]`)
	if err != nil {
		t.Fatalf("Parse(literal deep pattern): %v", err)
	}
	if got := mustResult(p.Values(FromValue(String("a"))).Collect()); len(got) != 0 {
		t.Fatalf("match with an over-deep pattern selected %d nodes, want 0", len(got))
	}
	// A pattern taken from the document is compiled at run time.
	doc := `[{"s":"a","p":"` + deep + `"}]`
	if got := mustResult(MustParse(`$[?match(@.s, @.p)]`).Values(FromValue(mustParseJSON(t, []byte(doc)))).Collect()); len(got) != 0 {
		t.Fatalf("match with an over-deep document pattern selected %d nodes, want 0", len(got))
	}
}

func FuzzParse(f *testing.F) {
	for _, query := range []string{
		`$`, `$[0]`, `$[ 0 ]`, `$['a b']`, `$..*`, `$[?@[0] == 1]`, `$[?@[ 0 ] == 1]`,
		`$[?length(@[ 'x' ]) == 1]`, `$[?count(@[ 'x' ]) == 1]`, `$[?match(@, 'a{01}')]`,
		`$[?match(@, '[\\p{Cn}]')]`, `$[`, `$[?(`, `$.\ufffd`, "$\xff", "",
	} {
		f.Add(query)
	}
	f.Fuzz(func(t *testing.T, query string) {
		if len(query) > 4096 {
			t.Skip()
		}
		p, err := Parse(query)
		if err != nil {
			var se *SyntaxError
			if !errors.As(err, &se) || se.Query != query || se.Offset < 0 || se.Offset > len(query) {
				t.Fatalf("Parse(%q) returned an invalid syntax error: %v", query, err)
			}
			return
		}
		if p == nil || p.String() != query {
			t.Fatalf("Parse(%q) did not preserve the query", query)
		}
		if p.IsSingular() {
			root := Object(Member{"a", Array(Int(1), Int(2))}, Member{"x", String("a")})
			got := mustResult(p.Values(FromValue(root)).Collect())
			if len(got) > 1 {
				t.Fatalf("singular query %q selected %d nodes", query, len(got))
			}
		}
	})
}

func FuzzIRegexp(f *testing.F) {
	for _, tc := range []struct{ pattern, input string }{
		{`a{01}`, "a"}, {`a{01}`, "a{01}"}, {`a{00,02}`, "aa"}, {`a{001,}`, "aaa"},
		{`[\p{Cn}]`, "\u0378"}, {`[^\p{Cn}]`, "a"}, {`[a\P{Cn}]`, "\n"},
		{`\p{C}`, "\u0378"}, {`a.c`, "a\nc"}, {`^a$`, "a"}, {`[a-z]+`, "abc"}, {`[`, ""},
	} {
		f.Add(tc.pattern, tc.input)
	}
	f.Fuzz(func(t *testing.T, pattern, input string) {
		if len(pattern) > 512 || len(input) > 2048 || !utf8.ValidString(pattern) || !utf8.ValidString(input) {
			t.Skip()
		}
		quoted, err := json.Marshal(pattern)
		if err != nil {
			t.Fatal(err)
		}
		var fullMatch, searchMatch bool
		for _, full := range []bool{true, false} {
			name := "search"
			if full {
				name = "match"
			}
			re, err := compileIRegexp(pattern, full)
			matched := err == nil && re.MatchString(input)
			if full {
				fullMatch = matched
			} else {
				searchMatch = matched
			}
			for _, tc := range []struct {
				query string
				root  *Value
			}{
				{fmt.Sprintf("$[?%s(@, %s)]", name, quoted), Array(String(input))},
				{fmt.Sprintf("$[?%s(@.s, @.p)]", name), Array(Object(Member{"s", String(input)}, Member{"p", String(pattern)}))},
			} {
				got := mustResult(MustParse(tc.query).Values(FromValue(tc.root)).Collect())
				if (len(got) == 1) != matched {
					t.Fatalf("%s on %q selected %d nodes, want match=%t", tc.query, input, len(got), matched)
				}
			}
		}
		if fullMatch && !searchMatch {
			t.Fatalf("pattern %q matches all of %q but search fails", pattern, input)
		}
	})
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
	if b := v.Get("b").Elems(); b[len(b)-1].text() != "xé\n" || b[3].float() != 1000 {
		t.Error("accessors returned unexpected values")
	}
	for _, bad := range []string{`{"a":1,"a":2}`, `[1,]`, `"\xff"`, `1 2`, ``} {
		if _, err := ParseJSON([]byte(bad)); err == nil {
			t.Errorf("ParseJSON(%q) succeeded, want error", bad)
		}
	}
	if !slices.Equal(nodePaths(mustNodes(MustParse(`$.a.*`).Nodes(FromValue(v)).Collect())), []string{`$['a']['z']`, `$['a']['y']`, `$['a']['x']`}) {
		t.Error("object member order not preserved")
	}
}

// ParseJSON lets jsontext read straight out of the caller's bytes, so it must
// neither modify them nor make the resulting Values depend on them.
func TestParseJSONDoesNotModifyInput(t *testing.T) {
	data := []byte(`{"a":[1,"x"],"b":"y","k\n\u00e9":["a\"b\\c\u0041",1.5e3,-0],"\ud83d\ude00":"\t"}`)
	orig := slices.Clone(data)
	v, err := ParseJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(data, orig) {
		t.Errorf("ParseJSON modified its input: %q", data)
	}
	want := v.String()
	for i := range data {
		data[i] = 'z'
	}
	if got := v.String(); got != want {
		t.Errorf("value changed with the input: %s, want %s", got, want)
	}
}

// wideObject returns an object of n members named k0, k1, ... . With dup, the
// name of the last member repeats the first one.
func wideObject(n int, dup bool) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		name := "k" + strconv.Itoa(i)
		if dup && i == n-1 {
			name = "k0"
		}
		fmt.Fprintf(&b, "%q:%d", name, i)
	}
	b.WriteByte('}')
	return b.String()
}

func TestParseJSONDuplicateNames(t *testing.T) {
	for _, tt := range []struct {
		doc string
		dup bool
	}{
		{`{"a":1,"a":2}`, true},
		{`{"a":1,"b":2}`, false},
		{`{"a":{"b":1,"b":2}}`, true},
		{`{"a":1,"\u0061":2}`, true},
		{`{"a":1,"A":2}`, false},
		{`[{"a":1,"a":2}]`, true},
		{`{"a":1,"a":{}}`, true},
		{wideObject(64, true), true},
		{wideObject(64, false), false},
		{wideObject(68, true), true},
		{wideObject(68, false), false},
	} {
		for _, parse := range []struct {
			name string
			fn   func([]byte) (*Value, error)
		}{
			{"ParseJSON", func(data []byte) (*Value, error) { return ParseJSON(data) }},
			{"ReadJSON", func(data []byte) (*Value, error) { return ReadJSON(bytes.NewReader(data)) }},
		} {
			_, err := parse.fn([]byte(tt.doc))
			if got := errors.Is(err, jsontext.ErrDuplicateName); got != tt.dup {
				t.Errorf("%s(%.40q): error = %v, want duplicate name = %v", parse.name, tt.doc, err, tt.dup)
			}
		}
		if tt.dup {
			continue
		}
		if _, err := ParseJSON([]byte(tt.doc), jsontext.AllowInvalidUTF8(true)); err != nil {
			t.Errorf("ParseJSON(%.40q) with options: %v", tt.doc, err)
		}
	}
	for _, parse := range []func([]byte, ...jsontext.Options) (*Value, error){
		ParseJSON,
		func(data []byte, opts ...jsontext.Options) (*Value, error) {
			return ReadJSON(bytes.NewReader(data), opts...)
		},
	} {
		v, err := parse([]byte(`{"a":1,"a":2}`), jsontext.AllowDuplicateNames(true))
		if err != nil || v.Len() != 2 || v.Get("a").String() != "1" {
			t.Errorf("with AllowDuplicateNames: value=%v, error=%v", v, err)
		}
	}
}

// liveHeap returns the number of bytes of live heap objects.
func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// Keeping one query result must not keep the rest of the parsed document
// alive, wherever the result is located in the document.
func TestQueryResultDoesNotRetainDocument(t *testing.T) {
	data := largeDocument(20000)
	for _, q := range []string{`$.target`, `$.items[0].id`, `$.items[10000].id`, `$.skip[5].tags`} {
		base := liveHeap()
		doc, err := ParseJSON(data)
		if err != nil {
			t.Fatal(err)
		}
		size := liveHeap() - base
		r, ok, err := MustParse(q).Values(FromValue(doc)).First()
		if err != nil || !ok {
			t.Fatalf("%s: no result, error = %v", q, err)
		}
		doc = nil
		if kept := int64(liveHeap()) - int64(base); kept > int64(size/20) {
			t.Errorf("%s: result keeps %d of %d bytes of the document alive", q, kept, size)
		}
		runtime.KeepAlive(r)
	}
}

func TestValueImmutable(t *testing.T) {
	if err := json.Unmarshal([]byte(`1`), Null()); !errors.Is(err, errNotZeroValue) {
		t.Errorf("Unmarshal into Null() error = %v, want errNotZeroValue", err)
	}
	if Null().Kind() != jsontext.KindNull || !Bool(true).bool() {
		t.Fatal("shared constants were modified")
	}

	elems := []*Value{nil, newInt(1)}
	a := Array(elems...)
	elems[1] = newInt(2)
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
	if got := unsafe.Sizeof(Value{}); got != 24 {
		t.Errorf("unsafe.Sizeof(Value{}) = %d, want 24", got)
	}
	// The index slot of a wide object reuses the Value field of the Member
	// before the first one, see Value.index.
	if got := unsafe.Sizeof(atomic.Pointer[map[string]int]{}); got != unsafe.Sizeof(Member{}.Value) {
		t.Errorf("unsafe.Sizeof(atomic.Pointer) = %d, want %d", got, unsafe.Sizeof(Member{}.Value))
	}
	if got := unsafe.Sizeof(block[[3]Member]{}); got != 96 {
		t.Errorf("unsafe.Sizeof(block[[3]Member]{}) = %d, want 96", got)
	}
	limit := uint64(math.MaxUint32) // a variable, so this compiles where int is 32 bits
	if fitsLen(int(limit+1)) || !fitsLen(int(limit)) {
		t.Errorf("fitsLen: limit is not math.MaxUint32")
	}
}

// TestValueTooLong checks that lengths beyond maxValueLen are reported as
// errors when decoding or parsing, and panic in the constructors. The limit
// is lowered so the test does not need 4 GiB inputs.
func TestValueTooLong(t *testing.T) {
	defer func(old uint64) { maxValueLen = old }(maxValueLen)
	maxValueLen = 3

	for _, src := range []string{`"abc"`, `123`, `[1,2,3]`, `{"long name":[1,2,3]}`, `[[1,2,3],"abc"]`, `{"a":1,"b":2,"c":3}`} {
		if _, err := ParseJSON([]byte(src)); err != nil {
			t.Errorf("ParseJSON(%s) = %v, want success", src, err)
		}
	}
	for _, src := range []string{`"abcd"`, `1234`, `-1.5`, `[1,2,3,4]`, `{"a":[[1,2,3,4]]}`, `["abcd"]`, `{"a":1,"b":2,"c":3,"d":4}`} {
		if _, err := ParseJSON([]byte(src)); !errors.Is(err, errValueTooLong) {
			t.Errorf("ParseJSON(%s) error = %v, want errValueTooLong", src, err)
		}
		var v Value
		if err := json.Unmarshal([]byte(src), &v); !errors.Is(err, errValueTooLong) {
			t.Errorf("json.Unmarshal(%s) error = %v, want errValueTooLong", src, err)
		}
	}

	var streamErr error
	for _, err := range MustParse(`$[0]`).Nodes(FromReader(strings.NewReader(`["abcd"]`))).All() {
		if err != nil {
			streamErr = err
			break
		}
	}
	if !errors.Is(streamErr, errValueTooLong) {
		t.Errorf("Stream error = %v, want errValueTooLong", streamErr)
	}

	for _, q := range []string{`$[?@ == 'abcd']`, `$[?@ == 1234]`} {
		if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), "too long") {
			t.Errorf("Parse(%q) error = %v, want literal too long", q, err)
		}
	}
	for _, q := range []string{`$[?@ == 'abc']`, `$['abcd']`, `$.abcdef`} {
		if _, err := Parse(q); err != nil {
			t.Errorf("Parse(%q) = %v, want success", q, err)
		}
	}

	for name, f := range map[string]func(){
		"String": func() { String("abcd") },
		"Array":  func() { Array(nil, nil, nil, nil) },
		"Object": func() { Object(Member{"a", nil}, Member{"b", nil}, Member{"c", nil}, Member{"d", nil}) },
	} {
		func() {
			defer func() {
				if r := recover(); r != errValueTooLong {
					t.Errorf("%s: recovered %v, want errValueTooLong", name, r)
				}
			}()
			f()
		}()
	}
	if String("abc").text() != "abc" || Array(nil, nil, nil).Len() != 3 {
		t.Error("values at the limit must be accepted")
	}
}

// TestValueUnion exercises the accessors of every kind, including empty and
// zero values, whose payload pointer may be nil.
func TestValueUnion(t *testing.T) {
	zero := &Value{}
	if zero.Get("a") != nil || zero.Len() != 0 || zero.Members() != nil || zero.Elems() != nil ||
		zero.text() != "" || zero.String() != "null" {
		t.Error("zero Value must behave as an invalid value")
	}

	for _, src := range []string{`""`, `[]`, `{}`} {
		v := mustParseJSON(t, []byte(src))
		if v.Len() != 0 || v.text() != "" || v.String() != src {
			t.Errorf("%s: Len=%d text=%q String=%s", src, v.Len(), v.text(), v)
		}
	}
	if e := mustParseJSON(t, []byte(`[]`)).Elems(); e == nil || len(e) != 0 {
		t.Errorf("Elems() of [] = %#v, want non-nil empty slice", e)
	}
	if e := Array().Elems(); e == nil || len(e) != 0 {
		t.Errorf("Array().Elems() = %#v, want non-nil empty slice", e)
	}
	if !String("").Equal(mustParseJSON(t, []byte(`""`))) || String("").Equal(String("a")) {
		t.Error("empty string equality")
	}

	v := mustParseJSON(t, []byte(`{"s":"héllo","n":-1.5e2,"a":[1,"x",[]],"o":{"k":null}}`))
	if got := v.Get("s").text(); got != "héllo" {
		t.Errorf("string = %q", got)
	}
	if n := v.Get("n"); n.text() != "-1.5e2" || n.float() != -150 {
		t.Errorf("number = %q, %v", n.text(), n.float())
	}
	// cap == len, so append(Elems(), x) copies instead of writing into the
	// shared backing array.
	a := v.Get("a").Elems()
	if len(a) != 3 || cap(a) != 3 || a[1].text() != "x" || a[2].Len() != 0 {
		t.Errorf("array = %v (cap %d)", a, cap(a))
	}
	if o := v.Get("o"); o.Len() != 1 || o.Get("k").Kind() != jsontext.KindNull {
		t.Errorf("object = %v", o)
	}

	// Unmarshaling copies the Value header; the copy must share the payload.
	var w Value
	if err := json.Unmarshal([]byte(`["a",{"b":2}]`), &w); err != nil {
		t.Fatal(err)
	}
	if we := w.Elems(); we[0].text() != "a" || we[1].Get("b").float() != 2 {
		t.Errorf("unmarshaled = %v", &w)
	}
}

// FuzzValue checks the accessors of parsed values against encoding/json/v2
// and checks that streaming and in-memory evaluation agree.
func FuzzValue(f *testing.F) {
	for _, s := range []string{
		`null`, `true`, `0`, `-1.5e300`, `""`, `"a\u00e9\n"`, `[]`, `{}`,
		`1e400`, `-1e400`, `[[1e309]]`, `{"a":1e400}`,
		`1.7976931348623157e308`, `1e-400`, `-1e-400`,
		`1e400 0`, `[1e400,]`, `{"a":1e400,"a":2}`,
		`{"a":[{"b":1,"a":[{"b":2}]},{"b":3}]}`, `{"a":{"a":{"b":{"b":4}}}}`,
		`[1,[2,[]],{"a":"b"}]`, `{"a":{"b":[1,2,3]},"c":"d","e":[{"f":1}]}`,
		`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"j":10}`,
	} {
		f.Add([]byte(s))
	}
	queries := []*Path{
		MustParse(`$..*`), MustParse(`$[*]`), MustParse(`$..a`), MustParse(`$[1:]`),
		MustParse(`$..a.b`), MustParse(`$..a[0]`), MustParse(`$..a[*]`), MustParse(`$..a[*].b`),
		MustParse(`$[?@ == 1 || @ == 'b' || length(@) > 1]`), MustParse(`$.a.b[-1]`),
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := ParseJSON(data)
		if valid := jsontext.Value(data).IsValid(); (err == nil) != valid && !errors.Is(err, ErrNumberOutOfRange) {
			t.Fatalf("ParseJSON error = %v, IsValid = %v", err, valid)
		}
		if err != nil {
			return
		}
		w, err := ParseJSON([]byte(v.String()))
		if err != nil || !w.Equal(v) || w.String() != v.String() {
			t.Fatalf("round trip of %s: %v, %v", v, w, err)
		}
		for _, p := range queries {
			want := mustNodes(p.Nodes(FromValue(v)).Collect())
			var got []Node
			for n, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					t.Fatalf("%s: Stream: %v", p, err)
				}
				got = append(got, n)
			}
			if !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
				t.Fatalf("%s: Stream %q, Query %q", p, nodePaths(got), nodePaths(want))
			}
		}
	})
}

// TestObjectLazyIndex checks that the name index of wide objects is built on
// the second lookup only, and that lookups agree before and after.
func TestObjectLazyIndex(t *testing.T) {
	// small has exactly indexThreshold members and is never indexed.
	var smallMembers []Member
	for i := range indexThreshold {
		smallMembers = append(smallMembers, Member{fmt.Sprintf("k%d", i), newInt(int64(i))})
	}
	small := Object(smallMembers...)

	// large has one member more than the threshold, and a duplicate name.
	var ms []Member
	for i := range indexThreshold + 1 {
		ms = append(ms, Member{fmt.Sprintf("k%d", i), newInt(int64(i))})
	}
	ms = append(ms, Member{"k0", newInt(int64(indexThreshold + 1))}) // shadowed by the first
	large := Object(ms...)

	state := func(v *Value) string {
		if v.Len() <= indexThreshold {
			return "none" // no index slot, see Value.index
		}
		switch p := v.index().Load(); p {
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
		small.Get(fmt.Sprintf("k%d", indexThreshold-1))
	}
	check(small, "none")

	lookups := []struct {
		name string
		want *Value
	}{{"k1", newInt(1)}, {"k0", newInt(0)}, {"z", nil}, {"k2", newInt(2)}}
	for i, lk := range lookups {
		if got := large.Get(lk.name); !got.Equal(lk.want) {
			t.Errorf("lookup %d: Get(%q) = %v, want %v", i, lk.name, got, lk.want)
		}
		if i == 0 {
			check(large, "scanned")
		}
	}
	check(large, fmt.Sprintf("indexed(%d)", indexThreshold+1))

	// Concurrent first lookups on a shared value must agree.
	var b strings.Builder
	b.WriteByte('{')
	for i := range indexThreshold + 1 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":%d`, i, i)
	}
	b.WriteByte('}')
	shared := mustParseJSON(t, []byte(b.String()))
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
	check(shared, fmt.Sprintf("indexed(%d)", indexThreshold+1))
}

func TestValueEqualDuplicates(t *testing.T) {
	dup := Object(Member{"a", newInt(1)}, Member{"a", newInt(2)})
	other := Object(Member{"a", newInt(1)}, Member{"b", newInt(2)})
	if dup.Equal(other) || other.Equal(dup) {
		t.Error("objects with different names compare equal")
	}
	single := Object(Member{"a", newInt(1)})
	if !dup.Equal(single) || !single.Equal(dup) {
		t.Error("duplicate member should be shadowed by the first one")
	}
}

func TestValueNumericPrecision(t *testing.T) {
	a := mustParseJSON(t, []byte(`9007199254740992`))
	b := mustParseJSON(t, []byte(`9007199254740993`))
	if a.Equal(b) {
		t.Error("distinct integers must not compare equal after float64 rounding")
	}
	for _, tt := range []struct {
		value *Value
		want  int64
	}{
		{a, 9007199254740992},
		{b, 9007199254740993},
	} {
		if got, ok := tt.value.As[int64](); !ok || got != tt.want {
			t.Errorf("As[int64] = %d, %v, want %d, true", got, ok, tt.want)
		}
	}
	if got := len(mustResult(MustParse(`$[?@ == 9007199254740992]`).Values(FromValue(Array(a, b))).Collect())); got != 1 {
		t.Errorf("exact comparison selected %d nodes, want 1", got)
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
		if got, ok := v.int64(); got != tt.want || ok != tt.ok {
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
	if x, err := ValueOf((*Value)(nil)); err != nil || x == nil || x.Kind() != jsontext.KindNull {
		t.Errorf("ValueOf(nil *Value) = %v, %v, want JSON null", x, err)
	}

	for _, tt := range []struct {
		input    string
		trailing bool
	}{
		{`1 2`, true},
		{`1 [`, true},
		{`1 x`, false},
	} {
		_, parseErr := ParseJSON([]byte(tt.input))
		_, readErr := ReadJSON(strings.NewReader(tt.input))
		for _, err := range []error{parseErr, readErr} {
			if err == nil || errors.Is(err, ErrTrailingData) != tt.trailing {
				t.Errorf("trailing input %q: error = %v, want ErrTrailingData = %v", tt.input, err, tt.trailing)
			}
		}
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
	f, ok = parse(`1e-400`).As[float64]()
	check("1e-400.As[float64]", f, ok, 0.0, true)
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

	// Missing members yield a nil *Value; As must handle nil receivers.
	if f, ok := parse(`{}`).Get("price").As[float64](); ok || f != 0 {
		t.Errorf("missing.As[float64] = %v, %v", f, ok)
	}
	for _, v := range []*Value{
		nil, new(Value), Null(), Array(), Array(newInt(1)), Object(), Object(Member{"a", newInt(1)}),
	} {
		checkAsRejected[bool](t, v)
		checkAsRejected[string](t, v)
		checkAsRejected[float32](t, v)
		checkAsRejected[float64](t, v)
		checkAsIntegers(t, v, 0, false, 0, false)
	}
}

func checkAsRejected[T Convertible](t *testing.T, v *Value) {
	t.Helper()
	var zero T
	if got, ok := v.As[T](); ok || got != zero {
		t.Errorf("%s.As[%T]() = %v, %v; want %v, false", v, zero, got, ok, zero)
	}
}

func checkAsSigned[I int | int8 | int16 | int32 | int64](t *testing.T, v *Value, want int64, wantOK bool) {
	t.Helper()
	wantOK = wantOK && int64(I(want)) == want
	if !wantOK {
		want = 0
	}
	if got, ok := v.As[I](); int64(got) != want || ok != wantOK {
		t.Errorf("%s.As[%T]() = %d, %v; want %d, %v", v, I(0), got, ok, want, wantOK)
	}
}

func checkAsUnsigned[U uint | uint8 | uint16 | uint32 | uint64](t *testing.T, v *Value, want uint64, wantOK bool) {
	t.Helper()
	wantOK = wantOK && uint64(U(want)) == want
	if !wantOK {
		want = 0
	}
	if got, ok := v.As[U](); uint64(got) != want || ok != wantOK {
		t.Errorf("%s.As[%T]() = %d, %v; want %d, %v", v, U(0), got, ok, want, wantOK)
	}
}

func checkAsIntegers(t *testing.T, v *Value, i int64, iok bool, u uint64, uok bool) {
	t.Helper()
	checkAsSigned[int](t, v, i, iok)
	checkAsSigned[int8](t, v, i, iok)
	checkAsSigned[int16](t, v, i, iok)
	checkAsSigned[int32](t, v, i, iok)
	checkAsSigned[int64](t, v, i, iok)
	checkAsUnsigned[uint](t, v, u, uok)
	checkAsUnsigned[uint8](t, v, u, uok)
	checkAsUnsigned[uint16](t, v, u, uok)
	checkAsUnsigned[uint32](t, v, u, uok)
	checkAsUnsigned[uint64](t, v, u, uok)
}

func checkAsBigRat(t *testing.T, v *Value, text string) {
	t.Helper()
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		t.Fatalf("big.Rat cannot parse %q", text)
	}
	n := r.Num()
	checkAsIntegers(t, v, n.Int64(), r.IsInt() && n.IsInt64(), n.Uint64(), r.IsInt() && n.IsUint64())
}

func TestAsIntegersAgainstBigRat(t *testing.T) {
	for _, digits := range []string{
		`1`, `10`, `100`, `120`, `9007199254740993`, `9223372036854775807`,
		`9223372036854775808`, `9223372036854775809`, `18446744073709551615`,
		`18446744073709551616`, `999999999999999999900`, `10000000000000000000001`,
	} {
		for point := 0; point <= len(digits); point++ {
			mantissa := digits[:point] + "." + digits[point:]
			if point == 0 {
				mantissa = "0" + mantissa
			}
			if point == len(digits) {
				mantissa += "0"
			}
			for exp := -25; exp <= 25; exp++ {
				for _, sign := range []string{"", "-"} {
					text := fmt.Sprintf("%s%sE%+d", sign, mantissa, exp)
					v := mustParseJSON(t, []byte(text))
					checkAsBigRat(t, v, text)
				}
			}
		}
	}
}

func FuzzAsIntegers(f *testing.F) {
	for _, text := range []string{
		`0`, `-0.0e+300`, `1e-400`, `42`, `1.0000000000000000001`,
		`4503599627370496.5`, `9007199254740993.0`, `9.007199254740993e15`,
		`9223372036854775807.0`, `-9223372036854775809`, `0.00100e3`,
		`18446744073709551615.0`, `184467440737095516150e-1`, `1e19`,
	} {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) == 0 || len(text) > 256 {
			return
		}
		v, err := ParseJSON([]byte(text))
		if err != nil || v.Kind() != jsontext.KindNumber {
			return
		}
		text = v.str()
		if e := strings.IndexAny(text, "eE"); e >= 0 {
			exp, err := strconv.ParseInt(text[e+1:], 10, 64)
			if err != nil || exp < -1024 || exp > 1024 {
				return
			}
		}
		checkAsBigRat(t, v, text)
	})
}

func TestAsExactIntegers(t *testing.T) {
	for _, tt := range []struct {
		text string
		i    int64
		iok  bool
		u    uint64
		uok  bool
	}{
		{`0`, 0, true, 0, true},
		{`-0`, 0, true, 0, true},
		{`-0.0e+999999999999999999999999`, 0, true, 0, true},
		{`0e-999999999999999999999999`, 0, true, 0, true},
		{`1e0000000000000000000000000001`, 10, true, 10, true},
		{`1e-0000000000000000000000000000`, 1, true, 1, true},
		{`127`, 127, true, 127, true},
		{`128`, 128, true, 128, true},
		{`-128.0`, -128, true, 0, false},
		{`-129`, -129, true, 0, false},
		{`255`, 255, true, 255, true},
		{`256`, 256, true, 256, true},
		{`32767`, 32767, true, 32767, true},
		{`32768`, 32768, true, 32768, true},
		{`-32768`, -32768, true, 0, false},
		{`-32769`, -32769, true, 0, false},
		{`65535`, 65535, true, 65535, true},
		{`65536`, 65536, true, 65536, true},
		{`2147483647`, 2147483647, true, 2147483647, true},
		{`2147483648`, 2147483648, true, 2147483648, true},
		{`-2147483648`, -2147483648, true, 0, false},
		{`-2147483649`, -2147483649, true, 0, false},
		{`4294967295`, 4294967295, true, 4294967295, true},
		{`4294967296`, 4294967296, true, 4294967296, true},
		{`9223372036854775807`, math.MaxInt64, true, math.MaxInt64, true},
		{`9223372036854775807.0`, math.MaxInt64, true, math.MaxInt64, true},
		{`9.223372036854775807e18`, math.MaxInt64, true, math.MaxInt64, true},
		{`9223372036854775808`, 0, false, 1 << 63, true},
		{`-9223372036854775808`, math.MinInt64, true, 0, false},
		{`-9223372036854775808.0`, math.MinInt64, true, 0, false},
		{`-9.223372036854775808E+18`, math.MinInt64, true, 0, false},
		{`-9223372036854775809`, 0, false, 0, false},
		{`-9223372036854776000`, 0, false, 0, false},
		{`-9223372036854775808.1`, 0, false, 0, false},
		{`9007199254740993`, 9007199254740993, true, 9007199254740993, true},
		{`9007199254740993.0`, 9007199254740993, true, 9007199254740993, true},
		{`9.007199254740993e15`, 9007199254740993, true, 9007199254740993, true},
		{`4503599627370496.5`, 0, false, 0, false},
		{`1.0000000000000000001`, 0, false, 0, false},
		{`1e-400`, 0, false, 0, false},
		{`-1e-400`, 0, false, 0, false},
		{`1e-999999999999999999999999`, 0, false, 0, false},
		{`1e19`, 0, false, 10000000000000000000, true},
		{`18446744073709551615`, 0, false, math.MaxUint64, true},
		{`18446744073709551615.0`, 0, false, math.MaxUint64, true},
		{`1.8446744073709551615E+19`, 0, false, math.MaxUint64, true},
		{`184467440737095516150e-1`, 0, false, math.MaxUint64, true},
		{`18446744073709551616`, 0, false, 0, false},
		{`18446744073709551615.1`, 0, false, 0, false},
		{`999999999999999999900e-2`, 0, false, 9999999999999999999, true},
		{`1000e-3`, 1, true, 1, true},
		{`1000e-4`, 0, false, 0, false},
		{`0.00100e3`, 1, true, 1, true},
		{`0.00012e5`, 12, true, 12, true},
		{`12.00e-1`, 0, false, 0, false},
		{`1.20e1`, 12, true, 12, true},
		{`1e308`, 0, false, 0, false},
	} {
		t.Run(tt.text, func(t *testing.T) {
			v := mustParseJSON(t, []byte(tt.text))
			checkAsIntegers(t, v, tt.i, tt.iok, tt.u, tt.uok)
			v, err := DecodeValue(jsontext.NewDecoder(strings.NewReader(tt.text)))
			if err != nil {
				t.Fatal(err)
			}
			checkAsIntegers(t, v, tt.i, tt.iok, tt.u, tt.uok)
		})
	}
}

func TestAsLongNumbers(t *testing.T) {
	zeros := strings.Repeat("0", 1<<20)
	for _, tt := range []struct {
		name, text string
		want       int64
		ok         bool
	}{
		{"Integer", "1." + zeros, 1, true},
		{"Fraction", "1." + zeros + "1", 0, false},
		{"ScaledInteger", "1" + strings.Repeat("0", 4096) + "e-4096", 1, true},
		{"ScaledFraction", "1" + strings.Repeat("0", 4096) + "e-4097", 0, false},
		{"TinyFraction", "0." + zeros + "1", 0, false},
		{"Zero", "-0." + zeros + "e999999999999999999999", 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := ParseJSON([]byte(tt.text))
			if err != nil {
				t.Fatal(err)
			}
			checkAsIntegers(t, v, tt.want, tt.ok, uint64(tt.want), tt.ok)
			if allocs := testing.AllocsPerRun(10, func() {
				v.As[int64]()
				v.As[uint64]()
			}); allocs != 0 {
				t.Errorf("integer conversions allocate %g times, want zero", allocs)
			}
		})
	}
}

func TestAsFloatBoundaries(t *testing.T) {
	for _, tt := range []struct {
		text string
		want float32
		ok   bool
	}{
		{`3.4028234663852886e38`, math.MaxFloat32, true},
		{`-3.4028234663852886e38`, -math.MaxFloat32, true},
		{`3.40282356e38`, math.MaxFloat32, true},
		{`3.4028236e38`, 0, false},
		{`-3.4028236e38`, 0, false},
		{`1e308`, 0, false},
		{`1.401298464324817e-45`, math.SmallestNonzeroFloat32, true},
		{`1e-50`, 0, true},
	} {
		v := mustParseJSON(t, []byte(tt.text))
		if got, ok := v.As[float32](); got != tt.want || ok != tt.ok {
			t.Errorf("%s.As[float32]() = %g, %v; want %g, %v", tt.text, got, ok, tt.want, tt.ok)
		}
	}
	for _, text := range []string{`9007199254740993`, `1.7976931348623157e308`, `-1e-400`} {
		v := mustParseJSON(t, []byte(text))
		want, err := strconv.ParseFloat(text, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := v.As[float64](); !ok || math.Float64bits(got) != math.Float64bits(want) {
			t.Errorf("%s.As[float64]() = %g, %v; want %g, true", text, got, ok, want)
		}
	}
}

// TestNumberOutOfRange checks that a number outside the range of float64 is
// reported instead of silently becoming +Inf: two such numbers would otherwise
// compare equal, which RFC 9535 Section 2.1 forbids (it requires an indication
// of overflow).
func TestNumberOutOfRange(t *testing.T) {
	for _, src := range []string{`1e400`, `-1e400`, `[[1e309]]`, `{"a":1e400}`} {
		if _, err := ParseJSON([]byte(src)); !errors.Is(err, ErrNumberOutOfRange) {
			t.Errorf("ParseJSON(%s) error = %v, want ErrNumberOutOfRange", src, err)
		}
	}
	for _, src := range []string{`1e308`, `1.7976931348623157e308`, `1e-400`, `-1e-400`, `0`, `-0`} {
		if _, err := ParseJSON([]byte(src)); err != nil {
			t.Errorf("ParseJSON(%s) = %v, want success", src, err)
		}
	}
	if _, err := Parse(`$[?@ == 1e400]`); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("Parse(number literal 1e400) error = %v, want a range error", err)
	}
	if _, err := MustParse(`$.a`).Nodes(FromJSON([]byte(`{"a":1e400}`))).Collect(); err == nil {
		t.Error("QueryJSON with an out-of-range number succeeded, want error")
	}
	// A streamed query does not decode the values it skips, so a number in an
	// untouched part of the document is not range-checked; see FromJSON.
	if _, err := MustParse(`$.keep`).Nodes(FromJSON([]byte(`{"keep":1,"drop":1e400}`))).Collect(); err != nil {
		t.Errorf("QueryJSON over a skipped out-of-range number = %v, want success", err)
	}
	var last error
	for _, err := range MustParse(`$[0]`).Nodes(FromReader(strings.NewReader(`[1e400]`))).All() {
		if err != nil {
			last = err
		}
	}
	if !errors.Is(last, ErrNumberOutOfRange) {
		t.Errorf("Stream error = %v, want ErrNumberOutOfRange", last)
	}
	if _, err := DecodeValue(jsontext.NewDecoder(strings.NewReader(`1e400`))); !errors.Is(err, ErrNumberOutOfRange) {
		t.Errorf("DecodeValue error = %v, want ErrNumberOutOfRange", err)
	}
}

func TestNumberConstructors(t *testing.T) {
	for _, tt := range []struct {
		v    *Value
		text string
	}{
		{Int(0), "0"},
		{Int(-42), "-42"},
		{Int(math.MaxInt64), "9223372036854775807"},
		{Int(math.MinInt64), "-9223372036854775808"},
		{Uint(7), "7"},
		{Uint(math.MaxUint64), "18446744073709551615"},
		{Float(0), "0"},
		{Float(math.Copysign(0, -1)), "-0"},
		{Float(1.5), "1.5"},
		{Float(-100), "-100"},
		{Float(1e20), "100000000000000000000"},
		{Float(1e21), "1e+21"},
		{Float(1e-7), "1e-7"},
		{Float(1.25e-7), "1.25e-7"},
		{Float(0.000001), "0.000001"},
		{Float(math.MaxFloat64), "1.7976931348623157e+308"},
	} {
		if tt.v.Kind() != jsontext.KindNumber || tt.v.String() != tt.text {
			t.Errorf("got %v %s, want number %s", tt.v.Kind(), tt.v, tt.text)
		}
		want, err := ParseJSON([]byte(tt.text))
		if err != nil || !tt.v.Equal(want) {
			t.Errorf("%s: not equal to its parsed text (%v)", tt.text, err)
		}
	}
	for _, f := range []float64{0, math.Copysign(0, -1), 1.5, 1e20, 1e21, 1e-6, 1e-7, 1.25e-7, 5e-324, -1e-100, math.MaxFloat64} {
		if v, err := ValueOf(f); err != nil || Float(f).String() != v.String() {
			t.Errorf("Float(%v) = %s, ValueOf = %v, %v; want the same text", f, Float(f), v, err)
		}
	}
	if i, ok := Int(math.MinInt64).As[int64](); !ok || i != math.MinInt64 {
		t.Errorf("Int(MinInt64).As[int64]() = %d, %v", i, ok)
	}
	if u, ok := Uint(math.MaxUint64).As[uint64](); !ok || u != math.MaxUint64 {
		t.Errorf("Uint(MaxUint64).As[uint64]() = %d, %v", u, ok)
	}
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Float(%v) did not panic", f)
				}
			}()
			Float(f)
		}()
	}

	for _, text := range []string{"0", "-0", "12", "1.50", "1E3", "2e-5", "-0.0e+00", "12345678901234567890123"} {
		v, err := Number(text)
		if err != nil || v.Kind() != jsontext.KindNumber || v.String() != text {
			t.Errorf("Number(%q) = %v, %v; want the number with its text kept", text, v, err)
		}
	}
	for _, text := range []string{"", "-", "01", "+1", "1.", ".5", "1e", "1e+", " 1", "1 ", "0x1", "NaN", "Infinity", "1_000"} {
		if v, err := Number(text); err == nil || errors.Is(err, ErrNumberOutOfRange) {
			t.Errorf("Number(%q) = %v, %v; want a syntax error", text, v, err)
		}
	}
	for _, text := range []string{"1e400", "-1e309"} {
		if _, err := Number(text); !errors.Is(err, ErrNumberOutOfRange) {
			t.Errorf("Number(%q) error = %v, want ErrNumberOutOfRange", text, err)
		}
	}
	if v, err := Number("1e-400"); err != nil || v.String() != "1e-400" {
		t.Errorf("Number(1e-400) = %v, %v; want underflow accepted", v, err)
	}
}

func TestParserAPI(t *testing.T) {
	var zp Parser
	if _, err := zp.Parse(`$[?length(@) > 1]`); err != nil {
		t.Errorf("zero Parser cannot parse built-in function: %v", err)
	}
	f := &Function[*Value]{
		Name: "nothing", Params: []Type{ValueType},
		Func: func(Args) *Value { return nil },
	}
	if err := zp.Register(f); err != nil {
		t.Fatal(err)
	}
	path := zp.MustParse(`$[?nothing(@) == 1]`)
	f.Name = "changed"
	f.Params[0] = NodesType
	f.Func = func(Args) *Value { return newInt(1) }
	doc := Array(newInt(1), newInt(2))
	if got := mustResult(path.Values(FromValue(doc)).Collect()); len(got) != 0 {
		t.Errorf("registered function changed after Register: got %v", got)
	}
	if _, err := zp.Parse(`$[?nothing(1) == 1]`); err != nil {
		t.Errorf("Params of registered function changed after Register: %v", err)
	}

	bad := NewParser()
	for name, f := range map[string]*Function[bool]{
		"nil":           nil,
		"no impl":       {Name: "bad", Params: []Type{ValueType}},
		"bad type":      {Name: "bad", Params: []Type{0}, Func: func(Args) bool { return true }},
		"bad high type": {Name: "bad", Params: []Type{NodesType + 1}, Func: func(Args) bool { return true }},
	} {
		if err := bad.Register(f); err == nil {
			t.Errorf("Register(%s) succeeded, want error", name)
		}
	}

	// Reading an argument with the wrong accessor or index yields the zero
	// value instead of panicking.
	if err := bad.Register(&Function[bool]{
		Name: "lenient", Params: []Type{ValueType},
		Func: func(a Args) bool {
			return a.Value(0) != nil && a.Nodes(0) == nil && !a.Logical(0) &&
				a.Value(-1) == nil && a.Value(1) == nil && a.Nodes(1) == nil && !a.Logical(1)
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := len(mustNodes(bad.MustParse(`$[?lenient(@)]`).Nodes(FromValue(doc)).Collect())); got != doc.Len() {
		t.Errorf("lenient() selected %d nodes, want %d", got, doc.Len())
	}

	p := MustParse(`$[*]`)
	for _, tt := range []struct {
		root    *Value
		one     string // value returned by QueryOne, or "" on error
		oneErr  error
		first   string // value returned by QueryFirst, or "" if none
		firstOK bool
	}{
		{Array(newInt(1)), "1", nil, "1", true},
		{doc, "", ErrMultipleMatches, "1", true},
		{Array(), "", ErrNoMatch, "", false},
		{nil, "", ErrNoMatch, "", false},
	} {
		v, err := p.Values(FromValue(tt.root)).One()
		if err != tt.oneErr || (err == nil) != (v != nil) || v != nil && v.String() != tt.one {
			t.Errorf("QueryOne(%v) = %v, %v; want %s, %v", tt.root, v, err, tt.one, tt.oneErr)
		}
		v, ok, err := p.Values(FromValue(tt.root)).First()
		if err != nil || ok != tt.firstOK || ok != (v != nil) || v != nil && v.String() != tt.first {
			t.Errorf("First(%v) = %v, %v, %v; want %s, %v", tt.root, v, ok, err, tt.first, tt.firstOK)
		}
	}
	if got := Array(mustResult(p.Values(FromValue(doc)).Collect())...).String(); got != `[1,2]` {
		t.Errorf("QueryValues = %s", got)
	}
}

// checkTerminals asserts that every terminal operation of r reports want
// instead of panicking.
func checkTerminals[T Node | *Value | jsontext.Value](t *testing.T, name string, r Results[T], want error) {
	t.Helper()
	if _, err := r.Collect(); !errors.Is(err, want) {
		t.Errorf("%s: Collect error = %v, want %v", name, err, want)
	}
	if _, err := r.One(); !errors.Is(err, want) {
		t.Errorf("%s: One error = %v, want %v", name, err, want)
	}
	if _, ok, err := r.First(); ok || !errors.Is(err, want) {
		t.Errorf("%s: First = %v, %v, want false, %v", name, ok, err, want)
	}
	n := 0
	for _, err := range r.All() {
		n++
		if !errors.Is(err, want) {
			t.Errorf("%s: All error = %v, want %v", name, err, want)
		}
	}
	if n != 1 {
		t.Errorf("%s: All yielded %d times, want 1", name, n)
	}
}

// TestMisuseErrors checks that misuse of the API is reported as an error by
// the terminal operations rather than as a panic.
func TestMisuseErrors(t *testing.T) {
	var nilPath, zeroPath = (*Path)(nil), &Path{}
	var nilParser *Parser
	var nilDecoder *jsontext.Decoder
	good := MustParse("$")

	checkTerminals(t, "zero Results", Results[Node]{}, ErrInvalidPath)
	checkTerminals(t, "nil Path.Nodes", nilPath.Nodes(FromValue(nil)), ErrInvalidPath)
	checkTerminals(t, "zero Path.Values", zeroPath.Values(FromValue(nil)), ErrInvalidPath)
	checkTerminals(t, "zero Path.Raw", zeroPath.Raw(FromJSON([]byte(`1`))), ErrInvalidPath)
	checkTerminals(t, "FromReader(nil)", good.Values(FromReader(nil)), ErrNilInput)
	checkTerminals(t, "FromDecoder(nil)", good.Nodes(FromDecoder(nilDecoder)), ErrNilInput)
	checkTerminals(t, "FromReader(nil) Raw", good.Raw(FromReader(nil)), ErrNilInput)

	if nilPath.IsSingular() || zeroPath.IsSingular() {
		t.Error("IsSingular of a nil or zero Path = true, want false")
	}
	if got := nilPath.String(); got != "" {
		t.Errorf("nil Path.String() = %q, want empty", got)
	}
	if got := zeroPath.String(); got != "" {
		t.Errorf("zero Path.String() = %q, want empty", got)
	}

	p, err := nilParser.Parse("$[?length(@) == 1]")
	if err != nil || p.String() != "$[?length(@) == 1]" {
		t.Errorf("nil Parser.Parse = %v, %v, want a built-in path", p, err)
	}
	if got := nilParser.MustParse("$"); got.String() != "$" {
		t.Errorf("nil Parser.MustParse = %q", got)
	}
	if err := nilParser.Register(&Function[bool]{Name: "f", Func: func(Args) bool { return true }}); err == nil {
		t.Error("nil Parser.Register succeeded, want an error")
	}
}

// TestMisuseErrorEdges covers the details of the nil checks: error
// classification, precedence, repeated and early-stopped iteration, and valid
// inputs that must not be mistaken for misuse.
func TestMisuseErrorEdges(t *testing.T) {
	good := MustParse("$")

	t.Run("classification", func(t *testing.T) {
		_, errPath := (*Path)(nil).Values(FromValue(nil)).Collect()
		_, errInput := good.Values(FromReader(nil)).Collect()
		if errors.Is(errPath, ErrNilInput) || errors.Is(errInput, ErrInvalidPath) {
			t.Errorf("errors are confused: path=%v input=%v", errPath, errInput)
		}
		if errors.Is(errPath, ErrNoMatch) || errors.Is(errInput, ErrNoMatch) {
			t.Error("misuse must not be reported as ErrNoMatch")
		}
	})

	t.Run("invalid path wins over nil input", func(t *testing.T) {
		_, err := (*Path)(nil).Values(FromReader(nil)).Collect()
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("error = %v, want ErrInvalidPath", err)
		}
	})

	t.Run("results are zero on error", func(t *testing.T) {
		nodes, err := good.Nodes(FromDecoder(nil)).Collect()
		if nodes != nil || err == nil {
			t.Errorf("Collect = %v, %v, want nil and an error", nodes, err)
		}
		v, err := good.Values(FromReader(nil)).One()
		if v != nil || err == nil {
			t.Errorf("One = %v, %v, want nil and an error", v, err)
		}
		n, ok, err := good.Nodes(FromReader(nil)).First()
		if ok || n != (Node{}) || err == nil {
			t.Errorf("First = %v, %v, %v, want zero, false and an error", n, ok, err)
		}
	})

	t.Run("All yields the error on every range", func(t *testing.T) {
		seq := good.Values(FromReader(nil)).All()
		for i := 0; i < 3; i++ {
			n := 0
			for v, err := range seq {
				n++
				if v != nil || !errors.Is(err, ErrNilInput) {
					t.Errorf("range %d: got %v, %v", i, v, err)
				}
			}
			if n != 1 {
				t.Errorf("range %d yielded %d items, want 1", i, n)
			}
		}
	})

	t.Run("All stops when the consumer breaks", func(t *testing.T) {
		n := 0
		good.Nodes(FromDecoder(nil)).All()(func(Node, error) bool {
			n++
			return false
		})
		if n != 1 {
			t.Errorf("yield called %d times, want 1", n)
		}
	})

	t.Run("All checks at call time", func(t *testing.T) {
		// A misused Results must not evaluate anything: the reader below
		// would fail the test if it were read.
		r := Results[Node]{src: FromReader(failingReader{t})}
		for _, err := range r.All() {
			if !errors.Is(err, ErrInvalidPath) {
				t.Errorf("error = %v, want ErrInvalidPath", err)
			}
		}
	})

	t.Run("valid inputs are not misuse", func(t *testing.T) {
		for name, src := range map[string]Source{
			"zero Source":      {},
			"FromValue(nil)":   FromValue(nil),
			"FromValue(value)": FromValue(Array(Int(1))),
			"FromJSON":         FromJSON([]byte(`[1]`)),
			"FromReader":       FromReader(strings.NewReader(`[1]`)),
			"FromDecoder":      FromDecoder(jsontext.NewDecoder(strings.NewReader(`[1]`))),
		} {
			if _, err := good.Values(src).Collect(); errors.Is(err, ErrNilInput) || errors.Is(err, ErrInvalidPath) {
				t.Errorf("%s: Collect error = %v, want no misuse error", name, err)
			}
		}
		// A nil or empty JSON text is an invalid document, not a nil input.
		_, err := good.Values(FromJSON(nil)).Collect()
		if err == nil || errors.Is(err, ErrNilInput) {
			t.Errorf("FromJSON(nil) error = %v, want a document error", err)
		}
	})

	t.Run("valid paths keep working", func(t *testing.T) {
		got, err := MustParse(`$[*]`).Values(FromJSON([]byte(`[1,2]`))).Collect()
		if err != nil || len(got) != 2 {
			t.Errorf("Collect = %v, %v, want two values", got, err)
		}
	})

	t.Run("nil Parser", func(t *testing.T) {
		var p *Parser
		var se *SyntaxError
		if _, err := p.Parse("$["); !errors.As(err, &se) {
			t.Errorf("nil Parser.Parse(invalid) error = %v, want *SyntaxError", err)
		}
		if _, err := p.Parse("$[?nosuch(@)]"); err == nil {
			t.Error("nil Parser.Parse accepted an unregistered function")
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Error("nil Parser.MustParse(invalid) did not panic")
				}
			}()
			p.MustParse("$[")
		}()
		// A nil Register must not turn a later Parse into a registered one.
		if err := p.Register(&Function[bool]{Name: "f", Func: func(Args) bool { return true }}); err == nil {
			t.Error("nil Parser.Register succeeded, want an error")
		}
		if _, err := p.Parse("$[?f(@)]"); err == nil {
			t.Error("function registered on a nil Parser became visible")
		}
	})

	t.Run("zero Parser", func(t *testing.T) {
		var p Parser
		if _, err := p.Parse("$[?length(@) == 1]"); err != nil {
			t.Errorf("zero Parser.Parse error = %v", err)
		}
	})
}

// failingReader fails the test if it is read.
type failingReader struct{ t *testing.T }

func (r failingReader) Read([]byte) (int, error) {
	r.t.Helper()
	r.t.Error("reader was read although the Results is invalid")
	return 0, io.EOF
}

// TestMustFillMismatch checks that a length function disagreeing with its
// writer panics instead of producing a corrupted location.
func TestMustFillMismatch(t *testing.T) {
	for _, size := range []int{len("/abc") - 1, len("/abc") + 1} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("mustFill with %d bytes for /abc did not panic", size)
				}
			}()
			b := make([]byte, size)
			mustFill(appendPointerToken(b[:0:size], "abc"), size)
		}()
	}
	b := make([]byte, len("/a~1b"))
	mustFill(appendPointerToken(b[:0:len(b)], "a/b"), len(b))
	if string(b) != "/a~1b" {
		t.Errorf("appendPointerToken wrote %q, want %q", b, "/a~1b")
	}
}

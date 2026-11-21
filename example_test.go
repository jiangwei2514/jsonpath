package jsonpath_test

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jiangwei2514/jsonpath"
)

func Example() {
	data := []byte(`{"store":{"book":[
		{"title":"Sayings of the Century","price":8.95},
		{"title":"Sword of Honour","price":12.99},
		{"title":"Moby Dick","price":8.99}
	]}}`)

	p := jsonpath.MustParse(`$.store.book[?@.price < 10].title`)
	nodes, err := p.Nodes(jsonpath.FromJSON(data)).Collect()
	if err != nil {
		panic(err)
	}
	for _, n := range nodes {
		fmt.Println(n.NormalizedPath(), n.Value)
	}
	// Output:
	// $['store']['book'][0]['title'] "Sayings of the Century"
	// $['store']['book'][2]['title'] "Moby Dick"
}

func ExamplePath_Nodes() {
	p := jsonpath.MustParse(`$.users[*].name`)
	nodes, err := p.Nodes(jsonpath.FromJSON([]byte(`{"users":[{"name":"alice"},{"name":"bob"}]}`))).Collect()
	if err != nil {
		panic(err)
	}
	values := make([]*jsonpath.Value, len(nodes))
	for i, node := range nodes {
		values[i] = node.Value
	}
	fmt.Println(values)
	for _, node := range nodes {
		fmt.Println(node.NormalizedPath())
	}
	// Output:
	// ["alice" "bob"]
	// $['users'][0]['name']
	// $['users'][1]['name']
}

func ExampleFunction_nodes() {
	parser := jsonpath.NewParser()
	if err := parser.Register(&jsonpath.Function[[]jsonpath.Node]{
		Name:   "first",
		Params: []jsonpath.Type{jsonpath.NodesType},
		Func: func(args jsonpath.Args) []jsonpath.Node {
			nodes := args.Nodes(0)
			if len(nodes) == 0 {
				return nil
			}
			return nodes[:1]
		},
	}); err != nil {
		panic(err)
	}
	path := parser.MustParse(`$[?value(first(@.tags[*])) == 'go'].name`)
	data := []byte(`[{"name":"alice","tags":["go","json"]},{"name":"bob","tags":[]}]`)
	nodes, err := path.Nodes(jsonpath.FromJSON(data)).Collect()
	if err != nil {
		panic(err)
	}
	for _, node := range nodes {
		fmt.Println(node.Value)
	}
	// Output:
	// "alice"
}

func ExamplePath_Raw() {
	p := jsonpath.MustParse(`$[*]`)
	dec := jsontext.NewDecoder(strings.NewReader(`["alice","bob"] {"next":true}`))
	var first jsontext.Value
	for raw, err := range p.Raw(jsonpath.FromDecoder(dec)).All() {
		if err != nil {
			panic(err)
		}
		first = bytes.Clone(raw)
		break
	}
	next, err := dec.ReadValue()
	if err != nil {
		panic(err)
	}
	fmt.Println(string(first))
	fmt.Println(string(next))
	// Output:
	// "alice"
	// {"next":true}
}

func ExampleFromReader() {
	r := strings.NewReader(`{"store":{"book":[
		{"title":"Sayings of the Century","price":8.95},
		{"title":"Sword of Honour","price":12.99}
	]}}`)
	p := jsonpath.MustParse(`$.store.book[?@.price < 10].title`)
	for n, err := range p.Nodes(jsonpath.FromReader(r)).All() {
		if err != nil {
			panic(err)
		}
		fmt.Println(n.Pointer(), n.Value)
	}
	// Output:
	// /store/book/0/title "Sayings of the Century"
}

func ExampleFromDecoder() {
	p := jsonpath.MustParse(`$.user.name`)
	dec := jsontext.NewDecoder(strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`))
	for dec.PeekKind() != jsontext.KindInvalid {
		for v, err := range p.Values(jsonpath.FromDecoder(dec)).All() {
			if err != nil {
				panic(err)
			}
			fmt.Println(v)
		}
	}
	// PeekKind reports KindInvalid both at EOF and on malformed input.
	if _, err := dec.ReadToken(); err != io.EOF {
		panic(err)
	}
	// Output:
	// "alice"
	// "bob"
}

func ExampleResults_One() {
	p := jsonpath.MustParse(`$.users[*].name`)
	for _, data := range []string{
		`{"users":[{"name":"alice"}]}`,
		`{"users":[]}`,
		`{"users":[{"name":"alice"},{"name":"bob"}]}`,
	} {
		v, err := p.Values(jsonpath.FromJSON([]byte(data))).One()
		switch {
		case errors.Is(err, jsonpath.ErrNoMatch):
			fmt.Println("no match")
		case errors.Is(err, jsonpath.ErrMultipleMatches):
			fmt.Println("several matches")
		case err != nil:
			panic(err)
		default:
			fmt.Println(v)
		}
	}
	// Output:
	// "alice"
	// no match
	// several matches
}

func ExampleParser_Register() {
	parser := jsonpath.NewParser()
	if err := parser.Register(&jsonpath.Function[*jsonpath.Value]{
		Name:   "upper",
		Params: []jsonpath.Type{jsonpath.ValueType},
		Func: func(args jsonpath.Args) *jsonpath.Value {
			s, ok := args.Value(0).As[string]()
			if !ok {
				return nil // Nothing
			}
			return jsonpath.String(strings.ToUpper(s))
		},
	}); err != nil {
		panic(err)
	}
	p := parser.MustParse(`$[?upper(@.name) == 'BOB']`)
	data := []byte(`[{"name":"alice"},{"name":"bob"},{"name":42}]`)
	nodes, err := p.Nodes(jsonpath.FromJSON(data)).Collect()
	if err != nil {
		panic(err)
	}
	for _, n := range nodes {
		fmt.Println(n.NormalizedPath(), n.Value)
	}
	// Output:
	// $[1] {"name":"bob"}
}

func ExampleValue_As() {
	v, err := jsonpath.ParseJSON([]byte(`{"name":"go","year":2009,"price":1.5e1}`))
	if err != nil {
		panic(err)
	}
	name, _ := v.Get("name").As[string]()
	year, _ := v.Get("year").As[int]()
	price, _ := v.Get("price").As[float64]()
	_, ok := v.Get("name").As[int]()
	fmt.Println(name, year, price, ok)
	// Output:
	// go 2009 15 false
}

func ExampleValueOf() {
	type book struct {
		Title string   `json:"title"`
		Tags  []string `json:"tags"`
	}
	v, err := jsonpath.ValueOf([]book{
		{Title: "Moby Dick", Tags: []string{"novel"}},
		{Title: "JSONPath", Tags: []string{"rfc", "json"}},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(v)
	titles, err := jsonpath.MustParse(`$[?count(@.tags[*]) > 1].title`).Values(jsonpath.FromValue(v)).Collect()
	if err != nil {
		panic(err)
	}
	fmt.Println(titles)
	// Output:
	// [{"title":"Moby Dick","tags":["novel"]},{"title":"JSONPath","tags":["rfc","json"]}]
	// ["JSONPath"]
}

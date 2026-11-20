package jsonpath_test

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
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

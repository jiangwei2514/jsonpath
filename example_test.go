package jsonpath_test

import (
	"fmt"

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

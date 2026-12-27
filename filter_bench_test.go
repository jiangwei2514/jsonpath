package jsonpath

import (
	"bytes"
	"strings"
	"testing"
)

func BenchmarkFilterNested(b *testing.B) {
	const item = `{"meta":{"stock":3,"name":"abc","unused":[1,2,3,4,5,6,7,8,9]},"price":10}`
	data := []byte("[" + strings.Repeat(item+",", 999) + item + "]")
	for _, tc := range []struct{ name, q string }{
		{"Miss", `$[?@.meta.stock > 4].meta.name`},
		{"Hit", `$[?@.meta.stock > 1].meta.name`},
		{"Function", `$[?length(@.meta.name) > 4].price`},
		{"WholeHit", `$[?@.price > 1]`},
	} {
		p := MustParse(tc.q)
		for _, src := range []string{"JSON", "Reader"} {
			b.Run(tc.name+"/"+src, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					input := FromJSON(data)
					if src == "Reader" {
						input = FromReader(bytes.NewReader(data))
					}
					for _, err := range p.Values(input).All() {
						if err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

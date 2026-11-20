package jsonpath

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"slices"
	"testing"
)

// ctsCase is a test case of the JSONPath Compliance Test Suite
// (https://github.com/jsonpath-standard/jsonpath-compliance-test-suite).
type ctsCase struct {
	Name            string           `json:"name"`
	Selector        string           `json:"selector"`
	Document        jsontext.Value   `json:"document"`
	Result          jsontext.Value   `json:"result"`
	Results         []jsontext.Value `json:"results"`
	ResultPaths     []string         `json:"result_paths"`
	ResultsPaths    [][]string       `json:"results_paths"`
	InvalidSelector bool             `json:"invalid_selector"`
}

func TestCompliance(t *testing.T) {
	data, err := os.ReadFile("testdata/cts/cts.json")
	if err != nil {
		t.Fatalf("read compliance test suite: %v", err)
	}
	var suite struct {
		Tests []ctsCase `json:"tests"`
	}
	if err := json.Unmarshal(data, &suite); err != nil {
		t.Fatalf("decode cts.json: %v", err)
	}
	if len(suite.Tests) == 0 {
		t.Fatal("no tests in cts.json")
	}
	for _, tc := range suite.Tests {
		t.Run(tc.Name, func(t *testing.T) {
			p, err := Parse(tc.Selector)
			if tc.InvalidSelector {
				if err == nil {
					t.Fatalf("Parse(%q) succeeded, want error", tc.Selector)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.Selector, err)
			}
			doc, err := ParseJSON(tc.Document)
			if err != nil {
				t.Fatalf("ParseJSON(document): %v", err)
			}
			checkResultMatrix(t, p, tc.Document, doc)
			nodes := mustNodes(p.Nodes(FromValue(doc)).Collect())
			if vals := mustResult(p.Values(FromValue(doc)).Collect()); !slices.Equal(vals, nodeValues(nodes)) {
				t.Errorf("QueryValues(%q) differs from Query", tc.Selector)
			}
			got := Array(nodeValues(nodes)...)
			gotPaths := nodePaths(nodes)

			if tc.Result != nil {
				want := mustParseJSON(t, tc.Result)
				if !got.Equal(want) {
					t.Errorf("Query(%q)\n got: %v\nwant: %v", tc.Selector, got, want)
				}
				if tc.ResultPaths != nil && !slices.Equal(gotPaths, tc.ResultPaths) {
					t.Errorf("Query(%q) paths\n got: %q\nwant: %q", tc.Selector, gotPaths, tc.ResultPaths)
				}
				return
			}
			for i, r := range tc.Results {
				want := mustParseJSON(t, r)
				if !got.Equal(want) {
					continue
				}
				if tc.ResultsPaths != nil && !slices.Equal(gotPaths, tc.ResultsPaths[i]) {
					continue
				}
				return
			}
			t.Errorf("Query(%q)\n got: %v %q\nwant one of: %s", tc.Selector, got, gotPaths, tc.Results)
		})
	}
}

func mustResult[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func mustNodes(nodes []Node, err error) []Node {
	return mustResult(nodes, err)
}

func nodeValues(nodes []Node) []*Value {
	values := make([]*Value, len(nodes))
	for i, node := range nodes {
		values[i] = node.Value
	}
	return values
}

func nodePaths(nodes []Node) []string {
	paths := make([]string, len(nodes))
	for i, node := range nodes {
		paths[i] = node.NormalizedPath()
	}
	return paths
}

func mustParseJSON(t *testing.T, data []byte) *Value {
	t.Helper()
	v, err := ParseJSON(data)
	if err != nil {
		t.Fatalf("ParseJSON(%s): %v", data, err)
	}
	return v
}

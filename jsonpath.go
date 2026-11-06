package jsonpath

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
)

// Parser parses JSONPath queries using a set of function extensions.
// The zero value is ready to use and knows the RFC 9535 built-in functions.
//
// A Parser may be used concurrently for parsing once all functions have been
// registered.
type Parser struct {
	funcs map[string]*Function
}

// builtinFuncs holds the built-in functions; it must not be modified.
var builtinFuncs = func() map[string]*Function {
	m := make(map[string]*Function)
	for _, f := range builtinFunctions() {
		m[f.Name] = f
	}
	return m
}()

// NewParser returns a parser that knows the RFC 9535 built-in functions
// length(), count(), match(), search() and value().
func NewParser() *Parser {
	return &Parser{funcs: maps.Clone(builtinFuncs)}
}

// Register adds a function extension, replacing any function with the same
// name. f is copied, so later changes to f do not affect the parser or the
// paths it has produced. It must not be called concurrently with Parse.
func (p *Parser) Register(f *Function) error {
	if err := f.validate(); err != nil {
		return err
	}
	fc := *f
	fc.Params = slices.Clone(f.Params)
	if p.funcs == nil {
		p.funcs = maps.Clone(builtinFuncs)
	}
	p.funcs[fc.Name] = &fc
	return nil
}

// Parse parses a JSONPath query. Errors are of type *SyntaxError.
func (p *Parser) Parse(query string) (*Path, error) {
	funcs := p.funcs
	if funcs == nil {
		funcs = builtinFuncs
	}
	ps := &parser{funcs: funcs, src: query}
	q, err := ps.parseQuery()
	if err != nil {
		return nil, err
	}
	return &Path{src: query, q: q, streamPrefix: streamPrefix(q, ps.absRef)}, nil
}

// MustParse is like [Parser.Parse] but panics if the query is invalid.
func (p *Parser) MustParse(query string) *Path {
	path, err := p.Parse(query)
	if err != nil {
		panic(err)
	}
	return path
}

var defaultParser = NewParser()

// Parse parses a JSONPath query using the built-in function extensions.
func Parse(query string) (*Path, error) {
	return defaultParser.Parse(query)
}

// MustParse is like [Parse] but panics if the query is invalid.
func MustParse(query string) *Path {
	return defaultParser.MustParse(query)
}

// Path is a compiled JSONPath query. It is safe for concurrent use.
type Path struct {
	src string
	q   *query
	// streamPrefix is the number of leading segments that can be evaluated
	// directly on a token stream (see stream.go).
	streamPrefix int
}

// String returns the source text of the query.
func (p *Path) String() string { return p.src }

// IsSingular reports whether the query is a singular query, i.e. it produces
// at most one node.
func (p *Path) IsSingular() bool { return p.q.isSingular() }

// Query applies the query to the root value and returns the resulting
// nodelist. Each node carries its Normalized Path.
func (p *Path) Query(root *Value) NodeList {
	if root == nil {
		return nil
	}
	ctx := &evalCtx{root: root}
	return p.q.eval(ctx, root, rootLocation)
}

// QueryValues is like [Path.Query] but returns only the values. It does not
// track node locations and is therefore cheaper.
func (p *Path) QueryValues(root *Value) []*Value {
	if root == nil {
		return nil
	}
	ctx := &evalCtx{root: root}
	return p.q.eval(ctx, root, nil).Values()
}

// QueryJSON parses data as JSON (see [ParseJSON]) and applies the query to
// it.
func (p *Path) QueryJSON(data []byte, opts ...jsontext.Options) (NodeList, error) {
	root, err := ParseJSON(data, opts...)
	if err != nil {
		return nil, fmt.Errorf("jsonpath: invalid JSON document: %w", err)
	}
	return p.Query(root), nil
}

// Get returns the value selected by the query if the result contains exactly
// one node. It reports false if the result is empty or has several nodes,
// even if the query is not singular (see [Path.IsSingular]); use
// [Path.Query] to tell these cases apart.
func (p *Path) Get(root *Value) (*Value, bool) {
	vs := p.QueryValues(root)
	if len(vs) != 1 {
		return nil, false
	}
	return vs[0], true
}

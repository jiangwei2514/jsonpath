package jsonpath

import "fmt"

// Parser parses JSONPath queries using a set of function extensions.
// The zero value is not usable; create parsers with [NewParser].
//
// A Parser may be used concurrently for parsing once all functions have been
// registered.
type Parser struct {
	funcs map[string]*Function
}

// NewParser returns a parser that knows the RFC 9535 built-in functions
// length(), count(), match(), search() and value().
func NewParser() *Parser {
	p := &Parser{funcs: make(map[string]*Function)}
	for _, f := range builtinFunctions() {
		p.funcs[f.Name] = f
	}
	return p
}

// Register adds a function extension, replacing any function with the same
// name. It must not be called concurrently with Parse.
func (p *Parser) Register(f *Function) error {
	if err := f.validate(); err != nil {
		return err
	}
	p.funcs[f.Name] = f
	return nil
}

// Parse parses a JSONPath query. Errors are of type *SyntaxError.
func (p *Parser) Parse(query string) (*Path, error) {
	ps := &parser{funcs: p.funcs, src: query}
	q, err := ps.parseQuery()
	if err != nil {
		return nil, err
	}
	return &Path{src: query, q: q, streamPrefix: streamPrefix(q, ps.absRef)}, nil
}

var defaultParser = NewParser()

// Parse parses a JSONPath query using the built-in function extensions.
func Parse(query string) (*Path, error) {
	return defaultParser.Parse(query)
}

// MustParse is like [Parse] but panics if the query is invalid.
func MustParse(query string) *Path {
	p, err := Parse(query)
	if err != nil {
		panic(err)
	}
	return p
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

// QueryJSON parses data as JSON and applies the query to it.
func (p *Path) QueryJSON(data []byte) (NodeList, error) {
	root, err := ParseJSON(data)
	if err != nil {
		return nil, fmt.Errorf("jsonpath: invalid JSON document: %w", err)
	}
	return p.Query(root), nil
}

// Get returns the value selected by the query if it selects exactly one node.
func (p *Path) Get(root *Value) (*Value, bool) {
	nodes := p.Query(root)
	if len(nodes) != 1 {
		return nil, false
	}
	return nodes[0].Value, true
}

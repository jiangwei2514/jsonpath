package jsonpath

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// Parser parses JSONPath queries using a set of function extensions.
// The zero value is ready to use and knows the RFC 9535 built-in functions.
//
// A Parser may be used concurrently for parsing once all functions have been
// registered. Copying an initialized Parser shares its function registry;
// use [NewParser] for independent registration.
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
// name. f and its Params slice are copied, so later changes to f do not affect
// the parser or the paths it has produced. State captured by Call is not copied.
// Replacing a function affects only paths parsed afterwards.
// Register must not run concurrently with any other operation on the parser.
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
	prefix, plans := streamPrefix(q, ps.absRef)
	return &Path{src: query, q: q, streamPrefix: prefix, streamPlans: plans}, nil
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
// A Path must be obtained from [Parse] or [Parser.Parse]; its zero value is
// not usable. Concurrent queries require immutable input Values and must not
// share a Reader or Decoder.
type Path struct {
	src string
	q   *query
	// streamPrefix is the number of leading segments that can be evaluated
	// directly on a token stream, and streamPlans holds how each of them
	// selects children (see stream.go).
	streamPrefix int
	streamPlans  []streamPlan
}

// String returns the source text of the query.
func (p *Path) String() string { return p.src }

// IsSingular reports whether the query follows the singular-query grammar of
// RFC 9535 Section 2.3.5.1, which guarantees at most one node. It is not a
// general cardinality analysis; for example, $[0:1] is not singular.
func (p *Path) IsSingular() bool { return p.q.isSingular() }

// Query applies the query to the root value and returns the resulting
// nodelist. Each node carries its Normalized Path and may share its Value with
// root. The result slice belongs to the caller; the Values remain immutable.
// A nil root selects no nodes. Empty results have length zero; callers should
// not depend on whether the slice is nil.
func (p *Path) Query(root *Value) NodeList {
	if root == nil {
		return nil
	}
	return p.q.collect(root, root, rootLocation)
}

// QueryValues is like [Path.Query] but returns only the values. It does not
// track node locations and is therefore cheaper. The result slice belongs to
// the caller, but its Values may be shared with root and remain immutable.
func (p *Path) QueryValues(root *Value) []*Value {
	return p.collectValues(root, 0)
}

// collectValues evaluates the query on root and returns the values of the
// first limit nodes, or of all nodes if limit is 0.
func (p *Path) collectValues(root *Value, limit int) []*Value {
	if root == nil {
		return nil
	}
	return p.q.collectValues(root, root, limit)
}

// QueryJSON applies the query to data, which must be a valid JSON text as
// defined by [ParseJSON]. The result is that of parsing data and calling
// [Path.Query]. The whole of data is validated either way; a number outside
// the range of float64 is reported only if the query materializes it, since a
// streamed query skips the values it does not select without decoding them.
//
// If at least the first segment of the query can be streamed (see
// [Path.StreamPrefix]), the query is evaluated on the token stream, so values
// that cannot match are never materialized. Otherwise data is parsed first.
func (p *Path) QueryJSON(data []byte, opts ...jsontext.Options) (NodeList, error) {
	var nodes NodeList
	var err error
	if p.streamPrefix > 0 {
		nodes, err = p.streamJSON(data, opts...)
	} else {
		var root *Value
		if root, err = ParseJSON(data, opts...); err == nil {
			nodes = p.Query(root)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("jsonpath: invalid JSON document: %w", err)
	}
	return nodes, nil
}

// QueryJSONRaw is like [Path.QueryJSON] but returns the JSON text of the
// resulting values instead of decoding them, like [Path.StreamRaw]. The values
// are those of [Path.QueryValues], in the same order, and the whole of data is
// validated.
//
// The text of a value that the stream reaches directly is a subslice of data,
// which must therefore not be modified while the results are in use; the
// encoding of a value that had to be decoded is allocated on its own.
// Borrowed results are read-only. Copy a result to detach it from data;
// otherwise even a small result can keep the whole input buffer alive.
func (p *Path) QueryJSONRaw(data []byte, opts ...jsontext.Options) ([]jsontext.Value, error) {
	vals, err := p.streamJSONRaw(data, opts...)
	if err != nil {
		return nil, fmt.Errorf("jsonpath: invalid JSON document: %w", err)
	}
	return vals, nil
}

// ErrNoMatch is returned by [Path.QueryOne] when the query selects no node.
var ErrNoMatch = errors.New("jsonpath: query selected no node")

// ErrMultipleMatches is returned by [Path.QueryOne] when the query selects
// more than one node.
var ErrMultipleMatches = errors.New("jsonpath: query selected more than one node")

// QueryOne returns the value of the only node selected by the query. It
// returns [ErrNoMatch] if the result is empty and [ErrMultipleMatches] if it
// has several nodes. A singular query (see [Path.IsSingular]) never returns
// ErrMultipleMatches. Evaluation stops at the second node.
func (p *Path) QueryOne(root *Value) (*Value, error) {
	if root == nil {
		return nil, ErrNoMatch
	}
	switch v, n := p.q.firstValue(root, root, 2); n {
	case 0:
		return nil, ErrNoMatch
	case 1:
		return v, nil
	default:
		return nil, ErrMultipleMatches
	}
}

// QueryFirst returns the value of the first node selected by the query, in
// the order of [Path.Query], and reports whether there was one. Evaluation
// stops at the first node.
func (p *Path) QueryFirst(root *Value) (*Value, bool) {
	if root == nil {
		return nil, false
	}
	v, n := p.q.firstValue(root, root, 1)
	return v, n > 0
}

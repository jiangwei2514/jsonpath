package jsonpath

import (
	"encoding/json/jsontext"
	"errors"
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
	funcs map[string]*function
}

// builtinFuncs holds the built-in functions; it must not be modified.
var builtinFuncs = func() map[string]*function {
	m := make(map[string]*function)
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
// name. T is inferred from f and determines the function's result type.
// f and its Params slice are copied, so later changes to f do not affect the
// parser or the paths it has produced. State captured by Func is not copied.
// Replacing a function affects only paths parsed afterwards.
// Register must not run concurrently with any other operation on the parser.
// It returns an error if p is nil.
func (p *Parser) Register[T FunctionResult](f *Function[T]) error {
	if p == nil {
		return errors.New("jsonpath: Register called on a nil *Parser")
	}
	fc, err := f.compile()
	if err != nil {
		return err
	}
	fc.Params = slices.Clone(f.Params)
	if p.funcs == nil {
		p.funcs = maps.Clone(builtinFuncs)
	}
	p.funcs[fc.Name] = fc
	return nil
}

// Parse parses a JSONPath query. Errors are of type *SyntaxError.
// A nil p parses with the built-in functions only.
func (p *Parser) Parse(query string) (*Path, error) {
	var funcs map[string]*function
	if p != nil {
		funcs = p.funcs
	}
	if funcs == nil {
		funcs = builtinFuncs
	}
	ps := &parser{funcs: funcs, src: query}
	q, err := ps.parseQuery()
	if err != nil {
		return nil, err
	}
	prefix, plans := streamPrefix(q, ps.absRef)
	byteSimple := !ps.absRef && byteSimpleQuery(q)
	var bytePlans []streamPlan
	if byteSimple {
		if prefix == len(q.segments) {
			bytePlans = plans
		} else {
			// Keep the plans of the streamed prefix, including their direct
			// flags, and compile the segments the streamer leaves to the walker.
			bytePlans = make([]streamPlan, len(q.segments))
			copy(bytePlans, plans)
			for i := prefix; i < len(q.segments); i++ {
				p, ok := bytePlanFor(q.segments[i], q.segments, i)
				if !ok {
					byteSimple = false
					bytePlans = nil
					break
				}
				bytePlans[i] = p
			}
		}
	}
	return &Path{src: query, q: q, streamPrefix: prefix, streamPlans: plans, byteSimple: byteSimple, bytePlans: bytePlans}, nil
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
// A Path must be obtained from [Parse] or [Parser.Parse]. The zero value and
// nil are not usable: IsSingular reports false, String returns "", and the
// Results from Nodes, Values and Raw return [ErrInvalidPath] from their
// terminal operations. Concurrent queries require
// immutable input Values and must not share a Reader or Decoder.
type Path struct {
	src string
	q   *query
	// streamPrefix is the number of leading segments that can be evaluated
	// directly on a token stream, and streamPlans holds how each of them
	// selects children (see stream.go).
	streamPrefix int
	streamPlans  []streamPlan
	// byteSimple selects direct evaluation on FromJSON bytes for queries whose
	// selectors need neither backtracking nor the general evaluator.
	byteSimple bool
	// bytePlans holds the selector plans used by the byte evaluator. For a
	// wholly streamable query it is streamPlans; a query with a descendant
	// segment needs plans for the segments the streamer leaves to the walker.
	bytePlans []streamPlan
}

// String returns the source text of the query, or "" for a nil or zero Path.
func (p *Path) String() string {
	if p == nil {
		return ""
	}
	return p.src
}

// valid reports whether p was obtained from Parse.
func (p *Path) valid() bool { return p != nil && p.q != nil }

// IsSingular reports whether the query follows the singular-query grammar of
// RFC 9535 Section 2.3.5.1, which guarantees at most one node. It is not a
// general cardinality analysis; for example, $[0:1] is not singular.
// It reports false for a nil or zero Path.
func (p *Path) IsSingular() bool {
	return p.valid() && p.q.isSingular()
}

// Nodes selects nodes together with their Normalized Paths and JSON Pointers.
// Evaluation starts only when a Results terminal operation is called.
func (p *Path) Nodes(src Source) Results[Node] {
	return Results[Node]{path: p.orNil(), src: src, kind: resultNodes}
}

// Values selects only values, without tracking node locations. It is cheaper
// than Nodes when paths are not needed.
func (p *Path) Values(src Source) Results[*Value] {
	return Results[*Value]{path: p.orNil(), src: src, kind: resultValues}
}

// Raw selects JSON text without tracking locations. Directly reached values
// preserve their input text, excluding surrounding whitespace; values that
// must be decoded for evaluation use their compact encoding instead. FromValue
// always produces compact encodings. See Results for text ownership rules.
func (p *Path) Raw(src Source) Results[jsontext.Value] {
	return Results[jsontext.Value]{path: p.orNil(), src: src, kind: resultRaw}
}

// orNil returns p, or nil if p is not usable, so that Results can detect it.
func (p *Path) orNil() *Path {
	if p.valid() {
		return p
	}
	return nil
}

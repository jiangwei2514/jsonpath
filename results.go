package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"iter"
)

// resultKind identifies the output of a Results, so that the terminal
// operations can branch on it without boxing a zero T into an interface.
type resultKind uint8

const (
	resultNodes resultKind = iota
	resultValues
	resultRaw
)

// Results is a lazy, typed query bound to a Source, not a cached result set.
// Obtain it from Path.Nodes, Path.Values or Path.Raw; the terminal operations
// of a zero Results return ErrInvalidPath.
// Constructing or copying Results does not evaluate the query or copy its input.
// Each call to Collect, One or First, and each iteration of All, evaluates anew.
// Value and JSON sources are replayable while their inputs remain immutable.
// Reader sources are not replayable; Decoder sources consume the next value on
// each evaluation. Copies share the input and its position. Results may be used
// concurrently only with immutable Value or JSON sources; Reader and Decoder
// sources must not be shared by concurrent consumers.
type Results[T Node | *Value | jsontext.Value] struct {
	path *Path
	src  Source
	kind resultKind
}

// ErrNoMatch is returned by Results.One when the query selects no node.
var ErrNoMatch = errors.New("jsonpath: query selected no node")

// ErrMultipleMatches is returned by Results.One when the query selects more
// than one node.
var ErrMultipleMatches = errors.New("jsonpath: query selected more than one node")

// ErrInvalidPath is returned by the terminal operations of a Results obtained
// from a nil or zero Path, or of a zero Results.
var ErrInvalidPath = errors.New("jsonpath: nil or zero Path; obtain it from Parse")

// ErrNilInput is returned by the terminal operations when the Source was built
// by FromReader with a nil reader or by FromDecoder with a nil decoder, and by
// DecodeValue when passed a nil decoder.
var ErrNilInput = errors.New("jsonpath: nil Reader or Decoder input")

// check reports a misuse of the API that is detected when evaluation starts.
func (r Results[T]) check() error {
	if r.path == nil {
		return ErrInvalidPath
	}
	if in := r.src.in; in != nil && in.missing() {
		return ErrNilInput
	}
	return nil
}

// All yields results in RFC 9535 order. It may yield results before detecting
// invalid JSON; an error is yielded last, with a zero result, and ends iteration.
// Stopping early follows the Source's input-consumption rules.
// Nodes and Values may be retained. Raw text is read-only and only guaranteed
// valid during the yield call or range-loop body. Use bytes.Clone there before
// retaining it, including before an early break or passing it to another goroutine.
func (r Results[T]) All() iter.Seq2[T, error] {
	// Misuse is detected once, here, so that the iterator below stays free of
	// the check. The error is still yielded, not dropped, so an empty
	// iterator is not used.
	if err := r.check(); err != nil {
		return func(yield func(T, error) bool) {
			var zero T
			yield(zero, err)
		}
	}
	return func(yield func(T, error) bool) {
		if r.src.isValue() {
			// A decoded value cannot fail, so the walk yields to the
			// iterator directly instead of through an adapter closure.
			r.walk(r.src.value, yield)
			return
		}
		err := r.run(func(v T) bool { return yield(v, nil) }, false, false, false)
		if err != nil {
			var zero T
			yield(zero, err)
		}
	}
}

// Collect returns all results, or nil and an error if evaluation fails. Empty
// results have length zero; callers should not depend on whether they are nil.
// The slice belongs to the caller; Values remain immutable and may share input
// Values. Node results are []Node; read each Node's Value and location directly.
// Raw text is read-only and can be retained, but is not necessarily independently
// owned: Reader and Decoder results are copied, whereas directly selected JSON
// results borrow the input buffer. Use bytes.Clone to detach borrowed results;
// even a small result can keep the whole buffer alive.
func (r Results[T]) Collect() ([]T, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	if r.src.isValue() {
		// Fast paths: a decoded value is the common case of a small query, so
		// the two direct outputs are inlined here instead of going through
		// collectValue.
		if root := r.src.value; root != nil {
			switch r.kind {
			case resultValues:
				return any(r.path.q.collectValues(root, root, 0)).([]T), nil
			case resultNodes:
				return any(r.path.q.collect(root, root, rootLocation)).([]T), nil
			}
			return r.collectValue(root), nil
		}
		return nil, nil
	}
	if r.src.in.kind == sourceJSON && r.path.streamPrefix == 0 && !r.path.byteSimple && r.kind != resultRaw {
		root, err := ParseJSON(r.src.in.data, r.src.in.opts...)
		if err != nil {
			return nil, documentError(err)
		}
		return r.collectValue(root), nil
	}
	var st struct {
		out    []T
		chunks *sliceBuilder[T]
	}
	err := r.run(func(v T) bool {
		// Keep a small result in an ordinary slice so that collecting a
		// single value does not allocate a builder. Larger results switch
		// to chunked collection to avoid repeated growth and copying.
		if st.chunks == nil && len(st.out) == builderSwitchLimit {
			st.chunks = &sliceBuilder[T]{contig: st.out, n: len(st.out)}
			st.out = nil
		}
		if st.chunks != nil {
			st.chunks.add(v)
		} else {
			st.out = append(st.out, v)
		}
		return true
	}, true, true, true)
	if err != nil {
		if r.src.in.kind == sourceJSON && len(r.src.in.opts) == 0 && r.path.streamPrefix == 0 && r.path.byteSimple && r.kind != resultRaw {
			// Without the byte path this branch parses the whole document
			// first, and ParseJSON has its own error precedence and
			// diagnostics for malformed input.
			if _, parseErr := ParseJSON(r.src.in.data); parseErr != nil {
				return nil, documentError(parseErr)
			}
		}
		return nil, err
	}
	if st.chunks != nil {
		return st.chunks.finish(), nil
	}
	return st.out, nil
}

// One returns the only result, ErrNoMatch if there are none, or
// ErrMultipleMatches if there are several. Evaluation stops at the second match.
// Input errors encountered during evaluation or required completion checks take
// precedence over cardinality errors. FromJSON validates the whole text;
// FromDecoder skips the rest of the current value and reports skip errors.
// FromReader stops without validating unread input after a second match, so
// ErrMultipleMatches may be returned even if later input is invalid.
// On error the result is zero. Raw ownership is the same as for Collect.
func (r Results[T]) One() (T, error) {
	var v T
	if err := r.check(); err != nil {
		return v, err
	}
	var n int
	if r.src.isValue() {
		// Fast path: a decoded value is evaluated by the walker directly,
		// without the closures of takeFirst, so the cost of a small query
		// stays close to that of calling the walker itself. Values, the
		// cheapest output, skips even the call to firstOf.
		if root := r.src.value; root != nil && r.kind == resultValues {
			var first *Value
			first, n = r.path.q.firstValue(root, root, 2)
			v = any(first).(T)
		} else {
			v, n = r.firstOf(root, 2)
		}
	} else {
		var err error
		if v, n, err = r.takeFirst(2); err != nil {
			var zero T
			return zero, err
		}
	}
	switch n {
	case 0:
		var zero T
		return zero, ErrNoMatch
	case 1:
		return v, nil
	default:
		var zero T
		return zero, ErrMultipleMatches
	}
}

// First returns the first result and whether one exists. Evaluation stops at
// the first match. FromJSON then validates the whole text; FromDecoder skips the
// rest of the current value and reports skip errors. FromReader stops without
// validating unread input, so a match may be returned even if later input is
// invalid. On error it returns a zero result and false. Raw ownership is the same
// as for Collect. FromValue never produces an input error.
func (r Results[T]) First() (T, bool, error) {
	if err := r.check(); err != nil {
		var zero T
		return zero, false, err
	}
	if r.src.isValue() {
		// Fast path, as in One.
		if root := r.src.value; root != nil && r.kind == resultValues {
			first, n := r.path.q.firstValue(root, root, 1)
			return any(first).(T), n > 0, nil
		}
		v, n := r.firstOf(r.src.value, 1)
		return v, n > 0, nil
	}
	v, n, err := r.takeFirst(1)
	if err != nil {
		var zero T
		return zero, false, err
	}
	return v, n > 0, nil
}

// firstOf evaluates Nodes or Raw on root until it finds limit results, and
// returns the first one, or zero, and the number of results found. One and
// First handle non-nil Values directly.
func (r Results[T]) firstOf(root *Value, limit int) (T, int) {
	var zero T
	if root == nil {
		return zero, 0
	}
	if r.kind == resultNodes {
		nd, n := r.path.q.firstNode(root, limit)
		return any(nd).(T), n
	}
	v, n := r.path.q.firstValue(root, root, limit)
	if n == 0 {
		return zero, 0
	}
	return any(jsontext.Value(v.AppendJSON(nil))).(T), n
}

func (r Results[T]) collectValue(root *Value) []T {
	if root == nil {
		return nil
	}
	switch r.kind {
	case resultNodes:
		return any(r.path.q.collect(root, root, rootLocation)).([]T)
	case resultValues:
		return any(r.path.q.collectValues(root, root, 0)).([]T)
	default:
		vals := r.path.q.collectValues(root, root, 0)
		if len(vals) == 0 {
			return nil
		}
		out := make([]jsontext.Value, len(vals))
		for i, v := range vals {
			out[i] = v.AppendJSON(nil)
		}
		return any(out).([]T)
	}
}

func (r Results[T]) takeFirst(limit int) (first T, count int, err error) {
	err = r.run(func(v T) bool {
		if count == 0 {
			first = v
		}
		count++
		return count < limit
	}, true, true, false)
	return
}

// walk evaluates decoded input without collecting an intermediate nodelist.
// It takes the iterator's yield, whose error is always nil here, so that All
// does not wrap it in one more closure.
func (r Results[T]) walk(root *Value, yield func(T, error) bool) {
	if root == nil {
		return
	}
	nodes := r.kind == resultNodes
	var emit func(Node) bool
	switch r.kind {
	case resultNodes:
		emit = func(n Node) bool { return yield(any(n).(T), nil) }
	case resultValues:
		emit = func(n Node) bool { return yield(any(n.Value).(T), nil) }
	default:
		emit = func(n Node) bool {
			return yield(any(jsontext.Value(n.Value.AppendJSON(nil))).(T), nil)
		}
	}
	q := r.path.q
	if q.singular && (!nodes || q.staticLoc != nil || len(q.segments) == 0) {
		if v := q.evalSingular(root, root); v != nil {
			loc := q.staticLoc
			if nodes && loc == nil {
				loc = rootLocation
			}
			emit(Node{Value: v, loc: loc})
		}
		return
	}
	w := walker{root: root, segs: q.segments, lazy: q.lazy, yield: emit}
	start := root
	if nodes {
		loc := rootLocation
		if q.prefixLen > 0 {
			start = evalSegments(root, q.segments[:q.prefixLen])
			if start == nil {
				return
			}
			w.segs = q.segments[q.prefixLen:]
			loc = q.prefixLoc
		}
		w.start(loc)
	}
	w.walk(0, start)
}

// run keeps transport, output conversion and completion policy independent.
// It evaluates JSON, Reader and Decoder sources only: the terminal operations
// handle a decoded value themselves.
func (r Results[T]) run(yield func(T) bool, retain, complete, share bool) error {
	in := r.src.in
	if in.kind == sourceJSON && len(in.opts) == 0 && r.path.byteSimple {
		return r.runBytes(yield, complete)
	}
	var dec *jsontext.Decoder
	switch in.kind {
	case sourceJSON:
		dec = newBufferedDecoder(in.data, in.opts)
	case sourceReader:
		dec = jsontext.NewDecoder(in.reader, in.opts...)
	case sourceDecoder:
		dec = in.decoder
	}
	var s *streamer
	switch r.kind {
	case resultNodes:
		s = r.path.newStreamer(dec, func(n Node, err error) bool {
			return err == nil && yield(any(n).(T))
		}, nil)
	case resultValues:
		s = r.path.newStreamer(dec, nil, func(v *Value, err error) bool {
			return err == nil && yield(any(v).(T))
		})
	default:
		s = r.path.newRawStreamer(dec, func(v jsontext.Value, err error) bool {
			if err != nil {
				return false
			}
			if retain && in.kind != sourceJSON {
				v = bytes.Clone(v)
			}
			return yield(any(v).(T))
		})
	}
	if in.kind == sourceJSON {
		s.buffered, s.vd.buffered, s.input = true, true, in.data
	}
	s.shareValues = share
	depth := dec.StackDepth()
	s.run()
	if s.err != nil {
		return documentError(s.err)
	}
	if s.stopped {
		switch in.kind {
		case sourceReader:
			return nil
		case sourceDecoder:
			err := skipToDepth(dec, depth, false)
			if complete {
				return documentError(err)
			}
			return nil
		case sourceJSON:
			if !complete {
				return nil
			}
			if err := skipToDepth(dec, depth, true); err != nil {
				return documentError(err)
			}
		}
	}
	if in.kind == sourceDecoder {
		return nil
	}
	return documentError(expectEOF(dec))
}

// runBytes evaluates a byteSimple query directly on its immutable JSON input.
// FromJSON Raw results already have retention ownership, so retain is not
// needed here; Values and Nodes are materialized by the byte evaluator.
func (r Results[T]) runBytes(yield func(T) bool, complete bool) error {
	e := &byteEvaluator{
		data:   r.src.in.data,
		segs:   r.path.q.segments,
		plans:  r.path.bytePlans,
		prefix: r.path.streamPrefix,
		static: r.path.q.staticLoc,
		tail:   staticTail(r.path.q.segments),
	}
	switch r.kind {
	case resultNodes:
		e.yield = func(n Node, err error) bool {
			return err == nil && yield(any(n).(T))
		}
	case resultValues:
		e.yieldValue = func(v *Value, err error) bool {
			return err == nil && yield(any(v).(T))
		}
	default:
		e.yieldRaw = func(v jsontext.Value, err error) bool {
			return err == nil && yield(any(v).(T))
		}
	}
	if err := e.run(complete); err != nil {
		if err != errByteSyntax {
			return documentError(err)
		}
		return r.byteValidationError(e, complete)
	}
	return nil
}

// byteValidationError replays a syntax error through the general streamer,
// discarding every result. This preserves its exact error and location even
// where tokenization and whole-value validation report different diagnostics.
// Replaying the early-stop position also preserves completion-error behavior.
func (r Results[T]) byteValidationError(e *byteEvaluator, complete bool) error {
	fallback := *r.path
	fallback.byteSimple = false
	results := Results[T]{path: &fallback, src: r.src, kind: r.kind}
	stopAt := 0
	if e.stopped {
		stopAt = e.produced
	}
	seen := 0
	err := results.run(func(T) bool {
		if stopAt == 0 {
			return true
		}
		seen++
		return seen < stopAt
	}, false, complete, false)
	if err == nil {
		// A scanner bug must not turn invalid fast-path behavior into success.
		return documentError(errors.New("jsonpath: byte scanner rejected a valid JSON document"))
	}
	return err
}

func documentError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("jsonpath: invalid JSON document: %w", err)
}

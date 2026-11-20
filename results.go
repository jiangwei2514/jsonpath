package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"iter"
)

// Results is a lazy, typed query bound to a Source. Obtain it from Path.Nodes,
// Path.Values or Path.Raw; its zero value is not usable. Each terminal operation
// evaluates the query anew, subject to the Source's replay and concurrency rules.
type Results[T Node | *Value | jsontext.Value] struct {
	path *Path
	src  Source
}

// ErrNoMatch is returned by Results.One when the query selects no node.
var ErrNoMatch = errors.New("jsonpath: query selected no node")

// ErrMultipleMatches is returned by Results.One when the query selects more
// than one node.
var ErrMultipleMatches = errors.New("jsonpath: query selected more than one node")

// All yields results in RFC 9535 order. It may yield results before detecting
// invalid JSON; an error is yielded last, with a zero result, and ends iteration.
// Stopping early follows the Source's input-consumption rules.
// Nodes and Values may be retained. Raw text is read-only and only guaranteed
// valid until the next iteration; use bytes.Clone to keep it.
func (r Results[T]) All() iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		err := r.run(func(v T) bool { return yield(v, nil) }, false, false)
		if err != nil {
			var zero T
			yield(zero, err)
		}
	}
}

// Collect returns all results, or nil and an error if evaluation fails. Empty
// results have length zero; callers should not depend on whether they are nil.
// The slice belongs to the caller; Nodes and Values remain immutable.
// Raw results can be retained: Reader and Decoder results are copied, whereas
// directly selected JSON results borrow the read-only input buffer. Clone those
// results to detach them; even a small result can keep the whole buffer alive.
func (r Results[T]) Collect() ([]T, error) {
	if r.src.kind == sourceValue {
		return r.collectValue(r.src.value), nil
	}
	var zero T
	_, raw := any(zero).(jsontext.Value)
	if r.src.kind == sourceJSON && r.path.streamPrefix == 0 && !raw {
		root, err := ParseJSON(r.src.data, r.src.opts...)
		if err != nil {
			return nil, documentError(err)
		}
		return r.collectValue(root), nil
	}
	var out []T
	err := r.run(func(v T) bool {
		out = append(out, v)
		return true
	}, true, true)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// One returns the only result, ErrNoMatch if there are none, or
// ErrMultipleMatches if there are several. Evaluation stops at the second
// match, then validates or skips remaining input as required by the Source.
// Input errors take precedence over cardinality errors. On error the result
// is zero. Raw ownership is the same as for Collect.
func (r Results[T]) One() (T, error) {
	v, n, err := r.first(2)
	if err == nil {
		switch n {
		case 0:
			err = ErrNoMatch
		case 1:
			return v, nil
		default:
			err = ErrMultipleMatches
		}
	}
	var zero T
	return zero, err
}

// First returns the first result and whether one exists. Evaluation stops at
// the first match, then validates or skips input as required by the Source.
// On error it returns a zero result and false. Raw ownership is the same as
// for Collect. FromValue never produces an input error.
func (r Results[T]) First() (T, bool, error) {
	v, n, err := r.first(1)
	if err != nil {
		var zero T
		return zero, false, err
	}
	return v, n > 0, nil
}

func (r Results[T]) collectValue(root *Value) []T {
	if root == nil {
		return nil
	}
	var zero T
	switch any(zero).(type) {
	case Node:
		return any([]Node(r.path.q.collect(root, root, rootLocation))).([]T)
	case *Value:
		return any(r.path.q.collectValues(root, root, 0)).([]T)
	default:
		var out []T
		r.walk(root, func(v T) bool {
			out = append(out, v)
			return true
		})
		return out
	}
}

func (r Results[T]) first(limit int) (T, int, error) {
	var zero T
	if r.src.kind == sourceValue {
		if r.src.value == nil {
			return zero, 0, nil
		}
		if _, ok := any(zero).(*Value); ok {
			v, n := r.path.q.firstValue(r.src.value, r.src.value, limit)
			return any(v).(T), n, nil
		}
	}
	return r.takeFirst(limit)
}

func (r Results[T]) takeFirst(limit int) (first T, count int, err error) {
	err = r.run(func(v T) bool {
		if count == 0 {
			first = v
		}
		count++
		return count < limit
	}, true, true)
	return
}

// walk evaluates decoded input without collecting an intermediate nodelist.
func (r Results[T]) walk(root *Value, yield func(T) bool) {
	if root == nil {
		return
	}
	var zero T
	_, nodes := any(zero).(Node)
	emit := func(n Node) bool {
		switch any(zero).(type) {
		case Node:
			return yield(any(n).(T))
		case *Value:
			return yield(any(n.Value).(T))
		default:
			return yield(any(jsontext.Value(n.Value.AppendJSON(nil))).(T))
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
func (r Results[T]) run(yield func(T) bool, retain, complete bool) error {
	if r.src.kind == sourceValue {
		r.walk(r.src.value, yield)
		return nil
	}
	var dec *jsontext.Decoder
	switch r.src.kind {
	case sourceJSON:
		dec = newBufferedDecoder(r.src.data, r.src.opts)
	case sourceReader:
		dec = jsontext.NewDecoder(r.src.reader, r.src.opts...)
	case sourceDecoder:
		dec = r.src.decoder
	}
	var zero T
	var s *streamer
	switch any(zero).(type) {
	case Node:
		s = r.path.newStreamer(dec, func(n Node, err error) bool {
			return err == nil && yield(any(n).(T))
		}, nil)
	case *Value:
		s = r.path.newStreamer(dec, nil, func(v *Value, err error) bool {
			return err == nil && yield(any(v).(T))
		})
	case jsontext.Value:
		s = r.path.newRawStreamer(dec, func(v jsontext.Value, err error) bool {
			if err != nil {
				return false
			}
			if retain && r.src.kind != sourceJSON {
				v = bytes.Clone(v)
			}
			return yield(any(v).(T))
		})
	}
	if r.src.kind == sourceJSON {
		s.buffered, s.vd.buffered, s.input = true, true, r.src.data
	}
	depth := dec.StackDepth()
	s.run()
	if s.err != nil {
		return documentError(s.err)
	}
	if s.stopped {
		switch r.src.kind {
		case sourceReader:
			return nil
		case sourceDecoder:
			err := skipToDepth(dec, depth)
			if complete {
				return documentError(err)
			}
			return nil
		case sourceJSON:
			if !complete {
				return nil
			}
			if err := skipToDepth(dec, depth); err != nil {
				return documentError(err)
			}
		}
	}
	if r.src.kind == sourceDecoder {
		return nil
	}
	return documentError(expectEOF(dec))
}

func documentError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("jsonpath: invalid JSON document: %w", err)
}

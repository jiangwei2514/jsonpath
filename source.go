package jsonpath

import (
	"encoding/json/jsontext"
	"io"
	"slices"
)

// Source describes the input to a query. Construct it with FromValue, FromJSON,
// FromReader or FromDecoder. The zero Source is equivalent to FromValue(nil).
// Constructing or copying a Source does not read or copy its input.
// Reader and Decoder sources share their input position across copies and must
// not be consumed concurrently. Value and JSON sources are replayable while
// their input remains immutable.
//
// A Source is small and is passed by value at every step of Nodes, Values, Raw
// and Results, so the text of a JSON, Reader or Decoder source lives in a
// separate record instead of in the Source itself.
type Source struct {
	value *Value // set by FromValue; nil for an empty value source
	in    *input // nil for a value source, set by the other constructors
}

// input is the record shared by copies of a JSON, Reader or Decoder Source. It
// is never modified after construction, so copies may share it freely.
type input struct {
	data    []byte
	opts    []jsontext.Options
	reader  io.Reader
	decoder *jsontext.Decoder
	kind    sourceKind
}

// isValue reports whether the source is an already decoded value.
func (s Source) isValue() bool { return s.in == nil }

type sourceKind uint8

const (
	sourceJSON sourceKind = iota
	sourceReader
	sourceDecoder
)

// FromValue queries an immutable, already decoded value. A nil value selects
// no nodes. Results may share Values with v.
func FromValue(v *Value) Source {
	return Source{value: v}
}

// FromJSON queries a single JSON text. data is not copied and must remain
// unchanged during evaluation and while borrowed Raw results are in use.
// Collect, One and First validate the whole text, including trailing input;
// stopping All early leaves the remaining input unvalidated.
// Unselected values may be skipped without decoding. ErrNumberOutOfRange is
// reported only for numbers that evaluation decodes.
func FromJSON(data []byte, opts ...jsontext.Options) Source {
	return Source{in: &input{kind: sourceJSON, data: data, opts: slices.Clone(opts)}}
}

// FromReader queries a single JSON text from r. Apart from whitespace, r must
// contain nothing else. Evaluation is lazy and consumes r; it is not replayable.
// Stopping early leaves unread input unvalidated; the decoder may read ahead.
// The source does not close r. Options are copied when the source is constructed.
func FromReader(r io.Reader, opts ...jsontext.Options) Source {
	return Source{in: &input{kind: sourceReader, reader: r, opts: slices.Clone(opts)}}
}

// FromDecoder queries the next JSON value from dec, including a value nested
// inside a document the caller is navigating. Node paths are relative to that
// value. Each evaluation consumes the next value, rather than replaying it.
// Stopping early skips the remainder of the current value. One and First report
// errors encountered while skipping; All cannot report them after its consumer
// has stopped. After an error the decoder state is unspecified.
func FromDecoder(dec *jsontext.Decoder) Source {
	return Source{in: &input{kind: sourceDecoder, decoder: dec}}
}

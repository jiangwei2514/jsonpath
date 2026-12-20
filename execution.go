package jsonpath

import "encoding/json/jsontext"

// executionPolicy makes the cross-cutting rules of one terminal operation
// explicit: when input validation is required after the consumer stops, whether
// Raw text must survive the yield, and whether decoded values may share slabs.
//
// Source-specific rules are implemented once in finish below. Evaluators keep
// their own hot-path mechanics (draining in the byte parser, decoder skips in
// the streamer), but consume the same policy rather than receiving unrelated
// booleans.
type executionPolicy struct {
	completion completionPolicy
	retention  retentionPolicy
	values     valueOwnership
}

type completionPolicy uint8

const (
	// stopWithoutCompletion is used by All: unread input need not be validated
	// when the consumer stops.
	stopWithoutCompletion completionPolicy = iota
	// requireCompletion is used by Collect, One and First. FromJSON validates
	// the whole text; FromDecoder finishes the current value and reports skip
	// errors; FromReader still stops immediately because the rest of its input
	// is explicitly allowed to remain unread.
	requireCompletion
)

type retentionPolicy uint8

const (
	// rawYieldScoped means Raw text is only valid for the current yield, as in
	// All. FromJSON text may borrow input, Reader/Decoder text may be reused.
	rawYieldScoped retentionPolicy = iota
	// rawRetainable means Raw text must remain valid after the terminal call.
	// Reader and Decoder output is copied; FromJSON may keep borrowing input.
	rawRetainable
)

type valueOwnership uint8

const (
	// valueStandalone keeps each decoded value independent so retaining one
	// does not retain slab siblings, as All and single-result terminals need.
	valueStandalone valueOwnership = iota
	// valueShareDecodeSlabs lets consecutive decoded results share slabs, as
	// Collect returns all of them anyway.
	valueShareDecodeSlabs
)

var (
	// All is lazy and yield-scoped: values must be standalone, Raw is valid
	// only during the loop body, and stopping early leaves input unvalidated.
	allPolicy = executionPolicy{
		completion: stopWithoutCompletion,
		retention:  rawYieldScoped,
		values:     valueStandalone,
	}
	// Collect retains all results, validates as required by the source, and
	// benefits from sharing decoded slabs across its result set.
	collectPolicy = executionPolicy{
		completion: requireCompletion,
		retention:  rawRetainable,
		values:     valueShareDecodeSlabs,
	}
	// One and First keep only one result, so slab sharing would retain
	// unrelated siblings without benefit.
	singlePolicy = executionPolicy{
		completion: requireCompletion,
		retention:  rawRetainable,
		values:     valueStandalone,
	}
)

func (p executionPolicy) requiresCompletion() bool {
	return p.completion == requireCompletion
}

func (p executionPolicy) retainsRaw(kind sourceKind) bool {
	return p.retention == rawRetainable && kind != sourceJSON
}

func (p executionPolicy) sharesValues() bool {
	return p.values == valueShareDecodeSlabs
}

// replayPolicy is for diagnostic replay through the non-byte backend: the
// caller discards results and only needs the same completion behavior.
func (p executionPolicy) replayPolicy() executionPolicy {
	p.retention = rawYieldScoped
	p.values = valueStandalone
	return p
}

// finish applies the Source-specific completion rules after the evaluator has
// consumed or stopped on the available input.
func (p executionPolicy) finish(in *input, dec *jsontext.Decoder, depth int, stopped bool) error {
	if stopped {
		switch in.kind {
		case sourceReader:
			// Unread input is intentionally not validated after an early stop.
			return nil
		case sourceDecoder:
			err := skipToDepth(dec, depth, false)
			if p.requiresCompletion() {
				return documentError(err)
			}
			// All cannot report skip errors after its consumer stopped.
			return nil
		case sourceJSON:
			if !p.requiresCompletion() {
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

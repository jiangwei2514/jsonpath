package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"io"
)

// Streaming evaluation.
//
// A query is split into a streamable prefix and a remainder. The prefix is
// evaluated directly on the jsontext token stream: values that cannot match
// are skipped with Decoder.SkipValue and never materialized. Once the prefix
// has been consumed, the selected value is decoded into a *Value and the
// remainder is evaluated in memory.
//
// A child segment is streamable if all of its selectors are
//
//   - name selectors ($.a, $['a']) or index selectors ($[3], $[0,1], $[-1]);
//     they are evaluated in selector order, so a value that a later selector
//     matches before an earlier one is kept until its turn comes
//   - a wildcard selector ($.*, $[*]), or a filter selector
//     ($[?@.price < 10]) that does not refer to the root; each filter candidate
//     is materialized on its own, keeping only the members that the filter and
//     the following segment can observe (see filterPlan.project)
//   - a slice selector with a positive step ($[1:10:2], $[-3:], $[:-1]);
//     negative bounds are resolved against the length of the array, so each
//     element is either emitted as soon as it is known to be selected, or
//     kept in a window of the size the bound needs
//
// Negative indexes work the same way: only the last elements of the array,
// the ones a negative index can reach, are kept while it is read.
//
// The window of a negative index or slice start keeps the raw JSON text of
// its elements, and decodes only the ones that are selected once the length
// of the array is known. The window of a negative slice end keeps its
// elements decoded, since most of them are results, and skips the elements
// that are not on the step.
//
// The results are in RFC 9535 order: the results of a child segment are those
// of its selectors concatenated in selector order (Section 2.5.1.2), and the
// results of a segment are concatenated in input nodelist order (Section
// 2.1.2). Selector order is the order of the children in the document only
// when the selectors happen to name them in that order, so a child that a
// later selector matches before an earlier one has to be kept until its turn
// comes. The children of an object are visited in document order, which is one
// of the orders that Sections 2.3.2.2 and 2.3.5.2 allow for wildcard and
// filter selectors, since the order of the members of an object is not
// stipulated; the children of an array are visited in array order, as those
// sections require.
//
// A buffered value kept in selector order or in a window can be followed by
// a singular tail that is evaluated directly on its validated text; only the
// selected descendant is decoded. Other kept values are decoded in full and
// the remaining segments are evaluated on them in memory.
//
// [Path.Raw] yields the JSON text of the values.
// Direct results are read as text (see streamer.final and rawScalar), as are
// values kept in selector order or in a window. Descendant containers are
// decoded to search for nested matches. A filter of the last segment decodes
// only what it tests.
//
// On a Reader or Decoder, a terminal named descendant, optionally followed by
// static name/index steps, [*], or [*] and a different name plus static steps,
// has its own token executor at the prefix boundary (see stream_descendant.go).
// Other descendants, negative-step slices and segments that mix a wildcard,
// slice or filter with other selectors are evaluated in memory on the subtree
// they apply to. On token inputs a filter referring to the root ($) normally
// requires the whole document. A filter on a named root member can instead
// use sibling fields as inputs (see stream_root.go).

// newBufferedDecoder returns a decoder of data. A *bytes.Buffer lets jsontext
// decode straight out of data, see ParseJSON.
func newBufferedDecoder(data []byte, opts []jsontext.Options) *jsontext.Decoder {
	return jsontext.NewDecoder(bytes.NewBuffer(data), opts...)
}

// skipToDepth consumes the rest of the current value, after the consumer
// stopped the iteration early, so that dec is positioned after it.
func skipToDepth(dec *jsontext.Decoder, depth int, buffered bool) error {
	for dec.StackDepth() > depth {
		var err error
		switch dec.PeekKind() {
		case jsontext.KindEndObject, jsontext.KindEndArray:
			_, err = dec.ReadToken()
		default:
			if buffered {
				_, err = dec.ReadValue()
			} else {
				err = dec.SkipValue()
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type streamer struct {
	dec      *jsontext.Decoder
	vd       valueDecoder // reused for every value materialized from dec
	segs     []*segment
	plans    []segmentPlan
	prefix   int
	keptTail tailPlan   // direct-tail optimization within the streamed prefix
	rest     streamTail // reusable state for the in-memory continuation
	// locs allocates the locations of the nodes of the streamed prefix; rest
	// has its own arena for the locations of the segments after it.
	locs  locArena
	yield func(Node, error) bool
	// yieldValue is set instead of yield by the values-only entry points. It
	// also disables location tracking: with a nil root, child and elem return
	// nil, so no location is ever allocated.
	yieldValue func(*Value, error) bool
	// yieldRaw is set instead of yield by the raw entry points, which yield
	// the JSON text of the values; it disables location tracking too. Direct
	// results are read as text (final and rawScalar). Values needed for
	// further evaluation, including descendant containers, use encode.
	yieldRaw func(jsontext.Value, error) bool
	// out holds the encoding of the last value yielded by encode.
	out   []byte
	start *location // rootLocation, or nil when paths are not tracked
	// buffered reports that dec reads from a FromJSON byte slice that outlives
	// the stream. Decoded values then share leaf slabs (see
	// valueDecoder.decodeShared), avoiding a slab allocation for each small
	// value. Retaining a result can therefore retain its slab siblings.
	//
	// A skipped or decoded value is also read with
	// [jsontext.Decoder.ReadValue], which validates it with a byte scan and
	// aliases that slice, instead of the token loop of
	// [jsontext.Decoder.SkipValue] or ReadToken; see valueDecoder.buffered.
	// Neither holds for a stream over an io.Reader: a yielded value must not
	// keep a slab of its siblings alive, and ReadValue would have to hold each
	// skipped or decoded value in memory.
	buffered bool
	// input is the FromJSON byte slice a buffered dec reads, or nil for other
	// sources. Raw text is taken from it (see readRaw) and outlives the stream.
	input []byte
	// shareValues lets successive decoded values share leaf and text slabs
	// when the terminal operation retains the results (Collect). All and
	// single-result terminals keep each value standalone so retaining one does
	// not retain unrelated siblings.
	shareValues bool
	stopped     bool // the consumer stopped the iteration
	err         error
	bufs        []streamBuf // per streamed segment, allocated on demand
	// name is scratch space for a filter candidate's key or the active
	// object keys in descendTokens. Neither survives the current traversal.
	name []byte
	// Reused by descendant queries applied to multiple streamed subtrees.
	descStack descendantStack
	// Reusable scratch for whole-candidate spans or ephemeral member text.
	rawSpans  []valueSpan
	rawStates []rawState
	rawResult []byte
}

// A suffix without compiled plans always resumes in memory. Keep its walker
// in the same allocation; token-only paths skip the collection builders.
type streamerWithWalker struct {
	streamer
	w walker
}

func (p *Path) newStreamer(dec *jsontext.Decoder, yield func(Node, error) bool, yieldValue func(*Value, error) bool) *streamer {
	var s *streamer
	if len(p.plan.segments) < len(p.q.segments) {
		both := new(streamerWithWalker)
		s = &both.streamer
		s.rest.w = &both.w
	} else {
		s = new(streamer)
	}
	s.dec, s.segs, s.plans = dec, p.q.segments, p.plan.segments
	s.prefix, s.keptTail = p.plan.streamPrefix(), p.plan.keptTail()
	s.yield, s.yieldValue = yield, yieldValue
	s.rest.lazy = p.q.lazy
	s.start = rootLocation
	if yieldValue != nil {
		s.start = nil
	}
	return s
}

// newRawStreamer returns a streamer for the raw entry points, which yield the
// JSON text of the values.
func (p *Path) newRawStreamer(dec *jsontext.Decoder, yield func(jsontext.Value, error) bool) *streamer {
	s := p.newStreamer(dec, nil, nil)
	s.yieldRaw = yield
	s.start = nil
	return s
}

// final reports whether a value that is input to segment i is a result that
// is yielded as text, so that it is never decoded: the query ends at i and the
// consumer takes the JSON text of the values.
func (s *streamer) final(i int) bool {
	return s.yieldRaw != nil && i == len(s.segs)
}

// yieldNode passes a result node to the consumer.
func (s *streamer) yieldNode(n Node) bool {
	var ok bool
	switch {
	case s.yieldRaw != nil:
		return s.yieldText(s.encode(n.Value))
	case s.yieldValue != nil:
		ok = s.yieldValue(n.Value, nil)
	default:
		ok = s.yield(n, nil)
	}
	if !ok {
		s.stopped = true
		return false
	}
	return true
}

// yieldText passes the JSON text of a result to the consumer of yieldRaw.
func (s *streamer) yieldText(raw []byte) bool {
	if !s.yieldRaw(raw, nil) {
		s.stopped = true
		return false
	}
	return true
}

// encode returns the JSON text of v, a result that was decoded, for yieldRaw.
// FromJSON results are encoded independently for retention. Other sources
// reuse the buffer until the next result; Results clones it when retaining
// results for Collect, One or First.
func (s *streamer) encode(v *Value) []byte {
	if s.input != nil {
		return v.AppendJSON(nil)
	}
	s.out = v.AppendJSON(s.out[:0])
	return s.out
}

// yieldErr passes an error to the consumer. Every error is yielded last.
func (s *streamer) yieldErr(err error) {
	switch {
	case s.yieldRaw != nil:
		s.yieldRaw(nil, err)
	case s.yieldValue != nil:
		s.yieldValue(nil, err)
	default:
		s.yield(Node{}, err)
	}
}

// run evaluates the query on the next value of the decoder. It reports
// whether the evaluation completed; on error the error has been yielded.
func (s *streamer) run() bool {
	if s.dec.PeekKind() == jsontext.KindInvalid {
		if _, err := s.dec.ReadToken(); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			s.err = err
		}
	} else {
		s.value(0, s.start)
	}
	if s.err != nil {
		s.yieldErr(s.err)
		return false
	}
	return !s.stopped
}

func (s *streamer) fail(err error) bool {
	s.err = err
	return false
}

// skip consumes the next value of the decoder without keeping it.
//
// With a buffered decoder, ReadValue validates the value with a byte scan and
// aliases the input, which is faster than the token loop of SkipValue, whose
// per-token bookkeeping costs about 40% more. On a stream, ReadValue would
// have to hold the whole value in memory instead of reading past it, so
// SkipValue is used.
func (s *streamer) skip() bool {
	var err error
	if s.buffered {
		_, err = s.dec.ReadValue()
	} else {
		err = s.dec.SkipValue()
	}
	if err != nil {
		return s.fail(err)
	}
	return true
}

// delim reads the next token of the decoder, which is the start or the end of
// the container being streamed.
func (s *streamer) delim() bool {
	if _, err := s.dec.ReadToken(); err != nil {
		return s.fail(err)
	}
	return true
}

// locOf returns the location of the child of loc that tok and j describe: the
// member named by tok, or the element at index j when j is not negative. The
// name is not materialized when no location is tracked.
func (s *streamer) locOf(loc *location, tok jsontext.Token, j int64) *location {
	if j >= 0 {
		return loc.elem(&s.locs, int(j))
	}
	if loc == nil {
		return nil
	}
	return loc.child(&s.locs, tok.String())
}

// eachChild visits the children of the object or array that segment i streams,
// in document order: the members of an object, or the elements of an array.
//
// visit receives the member name token for an object, or the element index for
// an array (j is then not negative), and must consume the child value and any
// name token. It reports whether to continue. eachChild returns the number of
// children and whether iteration completed.
func (s *streamer) eachChild(visit func(tok jsontext.Token, j int64) bool) (count int64, ok bool) {
	if s.dec.PeekKind() == jsontext.KindBeginObject {
		if !s.delim() {
			return 0, false
		}
		for ; s.dec.PeekKind() != jsontext.KindEndObject; count++ {
			tok, err := s.dec.ReadToken()
			if err != nil {
				return 0, s.fail(err)
			}
			if !visit(tok, -1) {
				return 0, false
			}
		}
	} else {
		if !s.delim() {
			return 0, false
		}
		for ; s.dec.PeekKind() != jsontext.KindEndArray; count++ {
			if !visit(jsontext.Token{}, count) {
				return 0, false
			}
		}
	}
	return count, s.delim()
}

// emit passes v, located at loc, through the segments from index i on in
// memory and yields the results as they are found.
//
// The location the streamed value was reached at is the start of the rest of
// the path: the segments evaluated in memory then add their own steps, and only
// for the nodes they emit.
func (s *streamer) emit(v *Value, loc *location, i int) bool {
	if i == len(s.segs) {
		return s.yieldNode(Node{Value: v, loc: loc})
	}
	w := s.tailWalker()
	w.start(loc)
	return w.walk(i, v)
}

// streamTail holds the state shared by successive in-memory walks.
type streamTail struct {
	root    *Value
	lazy    bool
	w       *walker
	pending *pendingQueue // non-nil only while walking a blocked descendant
}

// Initialize the continuation once, after any projected root is available.
// Buffered hits may need a walker even for an otherwise streamable path.
func (s *streamer) tailWalker() *walker {
	w := s.rest.w
	if w == nil {
		w = new(walker)
		s.rest.w = w
	}
	if w.yield == nil {
		w.root, w.segs, w.lazy = s.rest.root, s.segs, s.rest.lazy
		// Only descendant walks can be blocked by an unresolved ancestor.
		if w.lazy {
			w.yield = s.yieldTail
		} else {
			w.yield = s.yieldNode
		}
	}
	return w
}

func (s *streamer) yieldTail(n Node) bool {
	if q := s.rest.pending; q != nil {
		q.add(n)
		return true
	}
	return s.yieldNode(n)
}

// decode reads the next value of the decoder, which goes on to be evaluated.
func (s *streamer) decode() (*Value, error) {
	if s.buffered || s.shareValues {
		return s.vd.decodeShared(s.dec)
	}
	return s.vd.decode(s.dec)
}

// readRaw reads the next value of the decoder as raw text.
//
// The text ReadValue returns is valid only until the next read, unless the
// decoder reads s.input: ReadValue returns the exact bytes of the input, which
// end at InputOffset, so the same text is then taken from s.input, which
// outlives the stream.
func (s *streamer) readRaw() ([]byte, error) {
	raw, err := s.dec.ReadValue()
	if err != nil {
		return nil, err
	}
	if s.input != nil {
		end := s.dec.InputOffset()
		return s.input[end-int64(len(raw)) : end : end], nil
	}
	return raw, nil
}

// value processes the next value of the decoder, located at loc, as input
// of segment i. It returns false if processing must stop.
func (s *streamer) value(i int, loc *location) bool {
	if s.final(i) {
		// The value is a result that is yielded as text: it is read past
		// like a skipped value, and never decoded.
		raw, err := s.readRaw()
		if err != nil {
			return s.fail(err)
		}
		return s.yieldText(raw)
	}
	if i == s.prefix {
		if !s.buffered && i < len(s.plans) {
			boundary := &s.plans[i]
			if boundary.rootInputs > 0 {
				return s.rootFilter(loc)
			}
			if boundary.descNameOnly {
				return s.descendTokens(i, loc, descendantPlan{kind: descName, name: boundary.names.keys[0]})
			}
			if boundary.descendant != nil {
				return s.descendTokens(i, loc, *boundary.descendant)
			}
		}
		v, err := s.decode()
		if err != nil {
			return s.fail(err)
		}
		if i == 0 {
			s.rest.root = v
		}
		return s.emit(v, loc, i)
	}
	p := &s.plans[i]
	if s.buffered && s.keptTail.activeAt(i) {
		return s.direct(s.plans[i:s.prefix], loc)
	}
	kind := s.dec.PeekKind()
	obj := kind == jsontext.KindBeginObject
	if !obj && kind != jsontext.KindBeginArray {
		// The selectors of the segment select nothing from this value.
		return s.skip()
	}
	switch p.mode {
	case selectWildcard:
		// Members are visited in document order, which is one of the orders
		// RFC 9535 Sections 2.3.2.2 and 2.3.5.2 allow for objects, since the
		// order of their children is not stipulated; elements are visited in
		// array order, as those sections require.
		_, ok := s.eachChild(func(tok jsontext.Token, j int64) bool {
			return s.value(i+1, s.locOf(loc, tok, j))
		})
		return ok
	case selectNames:
		if obj && len(p.names.keys) == 0 || !obj && len(p.indexes.keys) == 0 {
			return s.skip()
		}
		return s.keyed(i, p, loc, obj)
	case selectFilter:
		return s.filter(i, p, loc)
	case selectSlice:
		if !obj {
			return s.arraySlice(i, p, loc)
		}
	}
	return s.skip()
}

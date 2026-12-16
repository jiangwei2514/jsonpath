package jsonpath

// sliceBuilder collects the results of a query without the repeated copying and
// pointer write barriers of growing a large slice by append. Go's large-slice
// growth factor makes collecting many results allocate several times their
// final size and copy the existing elements each time.
//
// Up to builderSwitchLimit elements are kept in one slice that doubles in
// size, which keeps small results cheap and avoids an extra copy for them.
// Beyond that, elements are kept in chunks whose sizes double up to
// builderMaxChunk and are then repeated. finish copies the chunks into one
// exactly sized result slice: the chunks hold the elements once and the result
// holds them once, so collecting n elements allocates about 2n instead of up to
// about 5n, and the result never has spare capacity.
type sliceBuilder[T any] struct {
	// contig holds the elements while they fit in the small contiguous phase.
	contig []T
	// initial is the capacity of the first allocation of contig. The zero
	// value means one element.
	initial int
	// chunked reports that the builder has moved to chunks. cur is the open
	// chunk, and lastCap is the capacity of the previous chunk, which decides
	// the next chunk size.
	chunked bool
	cur     []T
	lastCap int
	// stored holds completed chunks in order. The first four fit inline;
	// extra holds any beyond them.
	stored [4][]T
	extra  [][]T
	n      int
}

const (
	builderSwitchLimit = 256
	builderMaxChunk    = 4096
)

// add appends v to the collected elements.
func (b *sliceBuilder[T]) add(v T) {
	if !b.chunked {
		if len(b.contig) == cap(b.contig) {
			if cap(b.contig) >= builderSwitchLimit {
				b.switchToChunks()
				b.addChunked(v)
				return
			}
			nextCap := 2 * cap(b.contig)
			if nextCap == 0 {
				nextCap = b.initial
				if nextCap < 1 {
					nextCap = 1
				}
			}
			next := make([]T, len(b.contig), nextCap)
			copy(next, b.contig)
			b.contig = next
		}
		b.contig = append(b.contig, v)
		b.n++
		return
	}
	b.addChunked(v)
}

// switchToChunks stores the full contiguous slice as the first chunk and moves
// to chunked collection.
func (b *sliceBuilder[T]) switchToChunks() {
	b.chunked = true
	b.lastCap = cap(b.contig)
	b.store(b.contig)
	b.contig = nil
}

func (b *sliceBuilder[T]) addChunked(v T) {
	if len(b.cur) == cap(b.cur) {
		if b.cur != nil {
			b.store(b.cur)
		}
		nextCap := 2 * b.lastCap
		if nextCap > builderMaxChunk {
			nextCap = builderMaxChunk
		}
		if nextCap < 1 {
			nextCap = 1
		}
		b.lastCap = nextCap
		b.cur = make([]T, 0, nextCap)
	}
	b.cur = append(b.cur, v)
	b.n++
}

func (b *sliceBuilder[T]) store(c []T) {
	if b.nchunks() < len(b.stored) {
		b.stored[b.nchunks()] = c
		return
	}
	b.extra = append(b.extra, c)
}

func (b *sliceBuilder[T]) nchunks() int {
	n := 0
	for i := range b.stored {
		if b.stored[i] == nil {
			break
		}
		n++
	}
	return n + len(b.extra)
}

// len returns the number of collected elements.
func (b *sliceBuilder[T]) len() int { return b.n }

// finish returns the collected elements as a slice. The result has no spare
// capacity when it had to be flattened; a small result may keep its growth
// capacity, as a slice grown by append would.
func (b *sliceBuilder[T]) finish() []T {
	if b.n == 0 {
		return nil
	}
	if !b.chunked {
		return b.contig
	}
	out := make([]T, b.n)
	at := 0
	for i := range b.stored {
		if b.stored[i] == nil {
			break
		}
		at += copy(out[at:], b.stored[i])
	}
	for _, c := range b.extra {
		at += copy(out[at:], c)
	}
	copy(out[at:], b.cur)
	return out
}

package terminal

import "sync"

// ringInitialBytes is the backing array a ring starts with. An idle shell
// writes a prompt and little else, so the array grows to its capacity only
// as output arrives.
const ringInitialBytes = 8 << 10

// ringBuffer is a byte-oriented circular buffer used for session replay.
// Writes past the capacity drop the oldest bytes. All methods are safe for
// concurrent use.
type ringBuffer struct {
	mu sync.Mutex
	// capacity is the most bytes the buffer keeps. data grows to it
	// lazily; it wraps only once len(data) == capacity, so while it is
	// smaller the contents are data[:length] with start 0.
	capacity int
	data     []byte
	// start points at the oldest byte; length is how many bytes are currently
	// stored. When length == capacity the buffer is full and further writes
	// evict from start.
	start  int
	length int
}

func newRingBuffer(capacity int) *ringBuffer {
	if capacity <= 0 {
		capacity = 1
	}
	return &ringBuffer{capacity: capacity, data: make([]byte, min(capacity, ringInitialBytes))}
}

// append writes p into the buffer, evicting older bytes as necessary.
func (r *ringBuffer) append(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	capacity := r.capacity
	if len(p) >= capacity {
		// Only the last `capacity` bytes will survive; keep the tail.
		if len(r.data) < capacity {
			r.data = make([]byte, capacity)
		}
		copy(r.data, p[len(p)-capacity:])
		r.start = 0
		r.length = capacity
		return
	}
	if need := r.length + len(p); need > len(r.data) && len(r.data) < capacity {
		// Not yet wrapped: start is 0 and the contents are data[:length].
		grown := make([]byte, min(capacity, max(need, 2*len(r.data))))
		copy(grown, r.data[:r.length])
		r.data = grown
	}
	if len(r.data) < capacity {
		copy(r.data[r.length:], p)
		r.length += len(p)
		return
	}

	// Write into the buffer using at most two copy() calls so appends don't
	// cost one loop iteration per byte for typical 4KB chunks.
	writeStart := (r.start + r.length) % capacity
	firstChunk := capacity - writeStart
	if firstChunk > len(p) {
		firstChunk = len(p)
	}
	copy(r.data[writeStart:], p[:firstChunk])
	if firstChunk < len(p) {
		copy(r.data, p[firstChunk:])
	}

	overflow := r.length + len(p) - capacity
	if overflow > 0 {
		r.start = (r.start + overflow) % capacity
		r.length = capacity
	} else {
		r.length += len(p)
	}
}

// snapshot returns a new byte slice containing the ordered buffer contents
// from oldest to newest.
func (r *ringBuffer) snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]byte, r.length)
	firstLen := len(r.data) - r.start
	if firstLen > r.length {
		firstLen = r.length
	}
	copy(out, r.data[r.start:r.start+firstLen])
	if firstLen < r.length {
		copy(out[firstLen:], r.data[:r.length-firstLen])
	}
	return out
}

// Len returns the current number of stored bytes.
func (r *ringBuffer) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.length
}

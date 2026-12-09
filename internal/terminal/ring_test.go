package terminal

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// Each case appends in order and reads back the newest bytes up to the
// capacity. "wraps across the end" takes the two-copy write path that splits
// an append across the end of the backing array; "wraps repeatedly" keeps the
// start pointer consistent after repeated overflowing writes.
func TestRingBufferAppend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capacity int
		appends  []string
		want     string
	}{
		{"within capacity", 16, []string{"hello"}, "hello"},
		{"at capacity", 4, []string{"abcd", "ef"}, "cdef"},
		{"larger than capacity", 4, []string{"hello world"}, "orld"},
		{"evicts the oldest", 5, []string{"12345", "67"}, "34567"},
		{"wraps across the end", 8, []string{"abcd", "efghij"}, "cdefghij"},
		{"wraps repeatedly", 4, []string{"ab", "cd", "ef", "gh"}, "efgh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRingBuffer(tc.capacity)
			for _, chunk := range tc.appends {
				r.append([]byte(chunk))
			}
			if got := string(r.snapshot()); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if r.Len() != len(tc.want) {
				t.Fatalf("Len() = %d, want %d", r.Len(), len(tc.want))
			}
		})
	}
}

func TestRingBufferSnapshotIsCopy(t *testing.T) {
	r := newRingBuffer(8)
	r.append([]byte("abc"))
	s1 := r.snapshot()
	s1[0] = 'X'
	s2 := r.snapshot()
	if !bytes.Equal(s2, []byte("abc")) {
		t.Fatalf("snapshot mutated internal state: got %q", s2)
	}
}

// A ring starts with ringInitialBytes and grows only as output arrives, and
// its replay matches the newest bytes of everything appended across the
// growth, the wrap and repeated wraps.
func TestRingBufferGrowsLazily(t *testing.T) {
	const capacity = maxReplayBytes
	r := newRingBuffer(capacity)
	if got := cap(r.data); got != ringInitialBytes {
		t.Fatalf("a new ring holds %d bytes, want %d", got, ringInitialBytes)
	}
	r.append([]byte("$ "))
	if got := cap(r.data); got != ringInitialBytes {
		t.Fatalf("a prompt grew the ring to %d bytes", got)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	all := []byte("$ ")
	for i := 0; len(all) < 3*capacity; i++ {
		chunk := make([]byte, 1+rng.IntN(6000))
		for j := range chunk {
			chunk[j] = byte('a' + (i+j)%26)
		}
		r.append(chunk)
		all = append(all, chunk...)
		want := all[max(0, len(all)-capacity):]
		if got := r.snapshot(); !bytes.Equal(got, want) {
			t.Fatalf("after %d bytes the replay differs from the newest %d bytes", len(all), len(want))
		}
		if len(r.data) > capacity {
			t.Fatalf("the ring grew to %d bytes, past its capacity %d", len(r.data), capacity)
		}
	}
	if len(r.data) != capacity {
		t.Fatalf("a full ring holds %d bytes, want %d", len(r.data), capacity)
	}
	// An append larger than the capacity on a small ring keeps its tail.
	big := newRingBuffer(capacity)
	tail := bytes.Repeat([]byte("xyz"), capacity)
	big.append(tail)
	if got := big.snapshot(); !bytes.Equal(got, tail[len(tail)-capacity:]) {
		t.Fatal("an append past the capacity did not keep its tail")
	}
}

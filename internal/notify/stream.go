package notify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// StreamEvent is one raw transport event frame on a notification channel.
type StreamEvent struct {
	Seq  uint64
	Data json.RawMessage
	Gap  bool
}

// ErrStreamReconnect indicates that the notification stream encountered a gap
// or sequence discontinuity that requires reconnecting and replaying from the
// updated cursor.
var ErrStreamReconnect = errors.New("notify stream requires reconnect")

// StreamCursor reconciles replay and live event frames on a single ordered
// notification channel (`notification:present` or `notification:send`).
//
// It owns:
//   - Launch-aware cursor seeding (first connect starts from ReplayBaseline so
//     cold boot does not replay stale history; a subsequent peer restart resets
//     to 0 so alerts raised immediately after restart are not missed).
//   - Replay buffering so a live frame arriving ahead of older replayed frames
//     is sorted into sequence order before dispatch.
//   - Gap handling for evicted cursors, restarted heads, standalone control
//     gaps tied with a live frame at the same sequence, piggyback data-bearing
//     gaps, and live overflow gaps (signalling reconnect).
//   - Optional replay folding (folding superseded alerts/retractions by Send.ID
//     and silencing surviving replayed presentations).
const (
	// Match the transport event ring's 8192-event / 8 MiB retention capacity so
	// any legitimate full replay fits intact, while still bounding memory
	// against a misbehaving peer.
	maxStreamReplayEvents = 8192
	maxStreamReplayBytes  = 8 << 20
)

type StreamCursor struct {
	foldReplay    bool
	maxEvents     int
	maxBytes      int
	initialized   bool
	launchID      string
	lastSeq       uint64
	replayPending bool
	pending       []StreamEvent
	pendingBytes  int
}

// NewStreamCursor returns a cursor for one notification channel.
// Set foldReplay=true for peer feeds so replayed alerts fold by ID and
// surviving replayed presentations arrive silent.
func NewStreamCursor(foldReplay bool) *StreamCursor {
	return &StreamCursor{
		foldReplay: foldReplay,
		maxEvents:  maxStreamReplayEvents,
		maxBytes:   maxStreamReplayBytes,
	}
}

// LastSeq returns the current acknowledged sequence number.
func (c *StreamCursor) LastSeq() uint64 { return c.lastSeq }

// SetLastSeq seeds the cursor directly (for unit tests exercising specific
// sequence/gap boundaries without replaying earlier frames).
func (c *StreamCursor) SetLastSeq(seq uint64) {
	c.initialized = true
	c.lastSeq = seq
}

// BeginConnection prepares the cursor for a fresh connection and returns the
// lastSeq to request in the `replay` frame.
func (c *StreamCursor) BeginConnection(launchID string, replayBaseline uint64) uint64 {
	if !c.initialized {
		c.initialized = true
		c.launchID = launchID
		c.lastSeq = replayBaseline
	} else if launchID != "" && c.launchID != "" && launchID != c.launchID {
		// Peer restarted while we were running: replay from 0 so alerts
		// raised immediately after restart are delivered.
		c.launchID = launchID
		c.lastSeq = 0
	} else if launchID != "" {
		c.launchID = launchID
	}
	c.replayPending = true
	c.pending = c.pending[:0]
	c.pendingBytes = 0
	return c.lastSeq
}

// ObserveLaunchID checks an asynchronously received hello launchId (used by
// clients that send subscribe/replay before waiting for hello). If the server
// restarted with a new launchId while we already held a non-zero cursor,
// lastSeq resets to 0 and ErrStreamReconnect is returned so the caller redials
// and replays from 0 even when the new head matches or exceeds the old cursor.
func (c *StreamCursor) ObserveLaunchID(launchID string) error {
	if launchID == "" {
		return nil
	}
	if c.launchID == "" {
		c.launchID = launchID
		return nil
	}
	if c.launchID == launchID {
		return nil
	}
	c.launchID = launchID
	if c.lastSeq == 0 {
		return nil
	}
	c.lastSeq = 0
	c.pending = nil
	c.pendingBytes = 0
	c.replayPending = false
	return fmt.Errorf("%w: server launch changed", ErrStreamReconnect)
}

// Push accepts one event frame from the wire. While replay is in flight it
// buffers the frame until EndReplay; when live it validates ordering and
// returns the decoded Send (if any).
func (c *StreamCursor) Push(ev StreamEvent) ([]Send, error) {
	if c.replayPending {
		maxEvents := c.maxEvents
		if maxEvents <= 0 {
			maxEvents = maxStreamReplayEvents
		}
		maxBytes := c.maxBytes
		if maxBytes <= 0 {
			maxBytes = maxStreamReplayBytes
		}
		if len(c.pending) >= maxEvents || c.pendingBytes+len(ev.Data) > maxBytes {
			// Advance lastSeq ONLY across the contiguous prefix starting from
			// c.lastSeq (never jumping over a gap to an interleaved live frame
			// such as live seq 1000 ahead of replay 1..512), so reconnect makes
			// forward progress without silently skipping retained clears in
			// between.
			c.pending = append(c.pending, ev)
			sort.SliceStable(c.pending, func(i, j int) bool {
				if c.pending[i].Seq != c.pending[j].Seq {
					return c.pending[i].Seq < c.pending[j].Seq
				}
				return c.pending[i].Gap && !c.pending[j].Gap
			})
			prefix := c.lastSeq
			for _, p := range c.pending {
				if p.Seq <= prefix {
					continue
				}
				if p.Gap || prefix == 0 || p.Seq == prefix+1 {
					prefix = p.Seq
				} else {
					break
				}
			}
			c.lastSeq = prefix
			c.pending = nil
			c.pendingBytes = 0
			c.replayPending = false
			return nil, fmt.Errorf("%w: replay buffer limit exceeded", ErrStreamReconnect)
		}
		c.pending = append(c.pending, ev)
		c.pendingBytes += len(ev.Data)
		return nil, nil
	}
	send, ok, err := c.applyLive(ev)
	if err != nil || !ok {
		return nil, err
	}
	return []Send{send}, nil
}

// EndReplay flushes buffered replay/interleaved-live frames in sequence order.
func (c *StreamCursor) EndReplay() ([]Send, error) {
	buffered := c.pending
	c.pending = nil
	c.pendingBytes = 0
	c.replayPending = false

	sort.SliceStable(buffered, func(i, j int) bool {
		if buffered[i].Seq != buffered[j].Seq {
			return buffered[i].Seq < buffered[j].Seq
		}
		// Control-only gap markers sort before live data at the same seq so
		// the gap advances the cursor before the live data frame is admitted.
		return buffered[i].Gap && !buffered[j].Gap
	})

	var out []Send
	var gapHeadSeq uint64
	hasGapHead := false
	presentedAtGapHead := false

	for _, ev := range buffered {
		if ev.Gap {
			if ev.Seq > 0 && ev.Seq < c.lastSeq {
				// Cursor above restarted head (1..N still in ring): reset and
				// reconnect to replay 1..N.
				c.lastSeq = 0
				return nil, fmt.Errorf("%w: replay cursor above restarted head %d", ErrStreamReconnect, ev.Seq)
			}
			if ev.Seq == 0 {
				c.lastSeq = 0
				hasGapHead = false
				presentedAtGapHead = false
				continue
			}
			if ev.Seq > c.lastSeq {
				c.lastSeq = ev.Seq
			}
			if isControlOnlyData(ev.Data) {
				gapHeadSeq = ev.Seq
				hasGapHead = true
				presentedAtGapHead = false
				continue
			}
			// Piggyback gap carrying actual notification data: deliver its data.
			if send, ok := decodeValidSend(ev.Data); ok {
				out = append(out, send)
			}
			continue
		}

		allowGapHeadData := hasGapHead && ev.Seq == gapHeadSeq && !presentedAtGapHead
		if allowGapHeadData {
			presentedAtGapHead = true
		} else {
			if ev.Seq <= c.lastSeq {
				continue
			}
			if c.lastSeq > 0 && ev.Seq > c.lastSeq+1 {
				return nil, fmt.Errorf("%w: replay sequence gap expected %d got %d", ErrStreamReconnect, c.lastSeq+1, ev.Seq)
			}
			c.lastSeq = ev.Seq
		}
		if send, ok := decodeValidSend(ev.Data); ok {
			out = append(out, send)
		}
	}

	if c.foldReplay && len(out) > 0 {
		out = foldReplayedSends(out)
	}
	return out, nil
}

func (c *StreamCursor) applyLive(ev StreamEvent) (Send, bool, error) {
	if ev.Gap {
		return Send{}, false, fmt.Errorf("%w: live gap at seq %d", ErrStreamReconnect, ev.Seq)
	}
	if ev.Seq <= c.lastSeq {
		return Send{}, false, nil
	}
	if c.lastSeq > 0 && ev.Seq > c.lastSeq+1 {
		return Send{}, false, fmt.Errorf("%w: live sequence gap expected %d got %d", ErrStreamReconnect, c.lastSeq+1, ev.Seq)
	}
	c.lastSeq = ev.Seq
	send, ok := decodeValidSend(ev.Data)
	return send, ok, nil
}

// foldReplayedSends collapses multiple replayed frames targeting the same ID
// down to the final effective action and silences surviving replayed
// presentations so reconnect catch-up never plays stale sounds or raises alerts
// already retracted within the same replay batch.
func foldReplayedSends(sends []Send) []Send {
	lastIdx := make(map[string]int, len(sends))
	for i, s := range sends {
		lastIdx[s.ID] = i
	}
	out := make([]Send, 0, len(lastIdx))
	for i, s := range sends {
		if lastIdx[s.ID] != i {
			continue
		}
		if !s.Retract {
			s.Silent = true
		}
		out = append(out, s)
	}
	return out
}

func isControlOnlyData(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func decodeValidSend(raw json.RawMessage) (Send, bool) {
	if isControlOnlyData(raw) {
		return Send{}, false
	}
	var send Send
	if err := json.Unmarshal(raw, &send); err != nil {
		return Send{}, false
	}
	if err := ValidateSend(send); err != nil {
		return Send{}, false
	}
	return send, true
}

// ScopedID namespaces a peer notification ID under backendID while staying
// strictly within MaxIDBytes. Both presentations and retractions for the same
// (backendID, id) deterministically map to the exact same identifier.
func ScopedID(backendID, id string) string {
	prefixed := backendID + "|" + id
	if len(prefixed) <= MaxIDBytes {
		return prefixed
	}
	sum := sha256.Sum256([]byte(id))
	hashed := backendID + "|h:" + hex.EncodeToString(sum[:16])
	if len(hashed) <= MaxIDBytes {
		return hashed
	}
	full := sha256.Sum256([]byte(prefixed))
	return "h:" + hex.EncodeToString(full[:16])
}

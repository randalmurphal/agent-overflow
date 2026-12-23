package acp

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/provider"
)

const (
	chunkCoalesceWindow = 35 * time.Millisecond
	chunkCoalesceBytes  = 2048
)

// chunkCoalescer batches streamed text and thinking chunks into fewer
// events and tracks the open content block.
//
// mu is also the Session's emit gate: chunks, block stops, prompt
// confirmations and compaction boundaries are emitted while it is held, so
// they reach the consumer in stream order whichever goroutine emits them (the
// read loop, the coalesce timer or a prompt waiter). Methods named *Held run
// with mu held and emit; *Locked ones only change state. Lock order:
// chunkCoalescer.mu before Session.mu. Code holding Session.mu reads BlockOpen
// and never takes mu.
type chunkCoalescer struct {
	threadID string
	emit     func(provider.ProviderEvent)
	// turnID returns the Session's active turn; it takes Session.mu.
	turnID func() string
	// closing reports whether the Session has begun to close.
	closing func() bool
	// window is how long text waits for more before it is emitted.
	window time.Duration

	mu          sync.Mutex
	kind        provider.EventKind // of the buffered text
	buf         strings.Builder
	timer       *time.Timer
	timerArmed  bool
	activeBlock provider.EventKind
	closed      bool
	blockOpen   atomic.Bool
	// responseEnded is set once the model's response ended while its prompt
	// may go on (FlushResponse): the next text opens a block of its own.
	responseEnded bool
}

func (c *chunkCoalescer) init(threadID string, emit func(provider.ProviderEvent), turnID func() string, closing func() bool) {
	c.threadID = threadID
	c.emit = emit
	c.turnID = turnID
	c.closing = closing
	c.window = chunkCoalesceWindow
}

// Buffer adds text of kind (EventTextDelta or EventThinking) to the open
// block. Switching kind flushes and closes the previous block; a full buffer
// flushes at once, otherwise the coalesce timer flushes it.
func (c *chunkCoalescer) Buffer(kind provider.EventKind, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	turnID := c.turnID()
	ended := c.responseEnded
	c.responseEnded = false
	if c.activeBlock != "" && (c.activeBlock != kind || ended) {
		c.flushHeld(turnID)
		c.emitStopHeld(c.activeBlock, turnID)
	}
	c.setActiveBlockLocked(kind)
	c.kind = kind
	c.buf.WriteString(text)
	if c.buf.Len() >= chunkCoalesceBytes {
		c.flushHeld(turnID)
		return
	}
	if !c.timerArmed {
		if c.timer == nil {
			c.timer = time.AfterFunc(c.window, c.Flush)
		} else {
			c.timer.Reset(c.window)
		}
		c.timerArmed = true
	}
}

// Flush emits the buffered text and keeps the block open.
func (c *chunkCoalescer) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buf.Len() == 0 {
		c.stopTimerLocked()
		return
	}
	c.flushHeld(c.turnID())
}

// FlushResponse emits the buffered text at the end of a response whose
// prompt may go on. The block stays open, because the prompt's end closes
// it, but text of a later response in the prompt closes it first and never
// joins it.
func (c *chunkCoalescer) FlushResponse() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushHeld(c.turnID())
	c.responseEnded = c.activeBlock != ""
}

// CloseBlock flushes the buffered text and closes the open block.
func (c *chunkCoalescer) CloseBlock() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeBlockHeld()
}

// Hold runs fn with the emit gate held. Inside fn, closeBlockHeld flushes
// and closes the open block before fn emits its own events.
func (c *chunkCoalescer) Hold(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

// BlockOpen reports whether a content block is open, without the gate.
func (c *chunkCoalescer) BlockOpen() bool {
	return c.blockOpen.Load()
}

// Close drops buffered text, stops the timer and refuses later text. It
// waits for an emit in progress, so nothing is emitted through the
// coalescer once it returns.
func (c *chunkCoalescer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.stopTimerLocked()
	c.buf.Reset()
	c.setActiveBlockLocked("")
}

// closeBlockHeld is CloseBlock for a caller that holds the gate.
func (c *chunkCoalescer) closeBlockHeld() {
	turnID := c.turnID()
	// Report the block closed before emitting its tail: staged steer
	// promotion reads BlockOpen without the gate and must not see a block
	// that is only finishing.
	stop := c.activeBlock
	c.setActiveBlockLocked("")
	c.responseEnded = false
	c.flushHeld(turnID)
	c.emitStopHeld(stop, turnID)
}

func (c *chunkCoalescer) flushHeld(turnID string) {
	c.stopTimerLocked()
	if c.buf.Len() == 0 {
		return
	}
	text := c.buf.String()
	c.buf.Reset()
	if c.closing() {
		return
	}
	c.emit(provider.ProviderEvent{
		Kind:      c.kind,
		ThreadID:  c.threadID,
		TurnID:    turnID,
		Content:   text,
		Timestamp: time.Now(),
	})
}

func (c *chunkCoalescer) emitStopHeld(kind provider.EventKind, turnID string) {
	if kind == "" || c.closing() {
		return
	}
	blockType := "text"
	if kind == provider.EventThinking {
		blockType = "thinking"
	}
	meta, _ := json.Marshal(map[string]any{"blockType": blockType})
	c.emit(provider.ProviderEvent{
		Kind:      provider.EventContentBlockStop,
		ThreadID:  c.threadID,
		TurnID:    turnID,
		Meta:      meta,
		Timestamp: time.Now(),
	})
}

func (c *chunkCoalescer) setActiveBlockLocked(kind provider.EventKind) {
	c.activeBlock = kind
	c.blockOpen.Store(kind != "")
}

func (c *chunkCoalescer) stopTimerLocked() {
	if c.timerArmed {
		c.timer.Stop()
		c.timerArmed = false
	}
}

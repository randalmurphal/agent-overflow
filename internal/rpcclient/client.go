// Package rpcclient is the small serialized transport client shared by local
// owner commands and computer-to-computer calls. It holds no subscriptions.
package rpcclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sync"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/dispatchrefusal"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Client makes one call at a time on its connection. Once Hello or the
// first Call has run, a reader owns the connection: it drops event and
// heartbeat frames, answers the far side's pings, and ends Done when the
// connection does, so an idle client that is held for reuse is known dead
// before its next call.
type Client struct {
	conn *websocket.Conn
	mu   sync.Mutex
	next uint64

	reading sync.Once
	// reader joins the reader, which Close waits for after closing the
	// connection it blocks on.
	reader  workgroup.Group
	replies chan transport.ServerFrame
	// done closes when the reader stops; err is why, set before.
	done chan struct{}
	err  error
	// closing closes on Close, so a reader holding a reply nobody is
	// waiting for does not outlive the connection.
	closing   chan struct{}
	closeOnce sync.Once
	// capabilities are what the far side's hello advertised on this
	// connection, set once by Hello.
	launch       string
	capabilities []string
}

// New wraps an open connection. The read bound is the transport's own
// inbound bound, because this client reads what that transport sends: a
// paired computer answers an agent thread call with whole answers, whole
// transcript windows and whole item ranges, each of which is larger than a
// megabyte by design, and a reply over the bound closes the connection
// instead of returning an error the caller could act on.
func New(conn *websocket.Conn) *Client {
	conn.SetReadLimit(transport.DefaultReadLimit)
	return &Client{conn: conn, replies: make(chan transport.ServerFrame), done: make(chan struct{}), closing: make(chan struct{})}
}

// Close ends the connection and joins its reader.
func (c *Client) Close() {
	c.closeOnce.Do(func() { close(c.closing) })
	_ = c.conn.CloseNow()
	c.reader.Wait()
}

// Done is closed once the connection has ended after Hello or a Call
// started its reader.
func (c *Client) Done() <-chan struct{} { return c.done }

// startReader hands the connection to the reader. It runs with the values of
// the call that started it and lives until the connection ends.
func (c *Client) startReader(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	c.reader.Go(func() { c.read(ctx) })
}

func (c *Client) read(ctx context.Context) {
	defer close(c.done)
	for {
		var frame transport.ServerFrame
		if err := wsjson.Read(ctx, c.conn, &frame); err != nil {
			c.err = err
			return
		}
		if frame.Type != "rpc" {
			continue
		}
		select {
		case c.replies <- frame:
		case <-c.closing:
			c.err = net.ErrClosed
			return
		}
	}
}

// Hello is read before any remote mutation, so identity and feature support
// can be verified on the authenticated connection actually used for the call.
type Hello struct {
	LaunchID        string                `json:"launchId"`
	Routes          []computerroute.Route `json:"routes"`
	Type            string                `json:"type"`
	BackendID       string                `json:"backendId"`
	BundleVersion   string                `json:"bundleVersion,omitempty"`
	ProtocolVersion int                   `json:"protocolVersion"`
	Capabilities    []string              `json:"capabilities"`
}

// Ping round-trips a protocol ping, which the reader answers on this side
// and the far side's read loop on its own. A ping that times out leaves the
// connection open for the caller to close.
func (c *Client) Ping(ctx context.Context) error { return c.conn.Ping(ctx) }

// errHelloAfterReading is a Hello asked for once the reader owns the
// connection, which has already consumed the hello frame.
var errHelloAfterReading = errors.New("rpcclient: Hello must be read before the first Call")

func (c *Client) Hello(ctx context.Context) (Hello, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var frame Hello
	started := true
	c.reading.Do(func() { started = false })
	if started {
		return frame, errHelloAfterReading
	}
	err := wsjson.Read(ctx, c.conn, &frame)
	c.startReader(ctx)
	if err != nil {
		return frame, err
	}
	if frame.Type != "hello" {
		return frame, fmt.Errorf("computer did not identify itself")
	}
	c.launch = frame.LaunchID
	c.capabilities = frame.Capabilities
	return frame, nil
}

// Advertises reports whether the hello read on this connection advertised
// capability. A connection whose hello was never read advertises nothing.
func (c *Client) Advertises(capability string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.capabilities, capability)
}

// Error is a refusal the far side answered: its wire code and message, and
// the frame's mark of its dispatcher refusing before any method ran, when
// it sent one.
type Error struct {
	Code, Message string
	Dispatch      *dispatchrefusal.Refusal
}

// Error is what a person reads: the far side's message, except for a
// refusal its dispatcher gave before any method ran, which reads as
// dispatchrefusal words it whatever release that computer runs. Message
// keeps the wire text for logs and diagnosis.
func (e *Error) Error() string { return dispatchrefusal.Message(e.Code, e.Message, e.Dispatch) }

// DispatchRefusal is the far side's dispatcher refusing the call before
// any method ran (it does not have the method, or could not read its
// arguments), or nil for any other answer. Such a call did not run there.
func (e *Error) DispatchRefusal() *dispatchrefusal.Refusal {
	return dispatchrefusal.Read(e.Code, e.Message, e.Dispatch)
}

// Unsupported reports whether the far side does not have the method: the
// answer an older release gives for a call it predates.
func (e *Error) Unsupported() bool {
	refusal := e.DispatchRefusal()
	return refusal != nil && refusal.Kind == dispatchrefusal.KindUnsupported
}

// NotSentError marks a failed call whose request frame never reached the
// socket, so the far side cannot have acted on it. Every other failure of
// a call may have been read and run there.
type NotSentError struct{ Err error }

func (e NotSentError) Error() string { return e.Err.Error() }
func (e NotSentError) Unwrap() error { return e.Err }

// NotSent reports whether err says its request frame was never sent.
func NotSent(err error) bool {
	var never NotSentError
	return errors.As(err, &never)
}

// errConnectionEnded is a call made on a connection whose reader has
// already stopped and that reported no reason.
var errConnectionEnded = errors.New("rpcclient: the connection has ended")

// Call makes one call. A failure before the request frame is handed to the
// socket (an argument or result that cannot be used, a context already
// done, a connection already ended) is a NotSentError; a failure from the
// write onward may follow a request the far side read.
func (c *Client) Call(ctx context.Context, method string, result any, params ...any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reading.Do(func() { c.startReader(ctx) })
	frame, err := c.request(ctx, method, result, params)
	if err != nil {
		return NotSentError{err}
	}
	if err := wsjson.Write(ctx, c.conn, frame); err != nil {
		if ctx.Err() != nil {
			c.Close()
			return ctx.Err()
		}
		return err
	}
	return c.await(ctx, frame.ID, result)
}

// request prepares one call's frame, or says why it cannot be sent.
func (c *Client) request(ctx context.Context, method string, result any, params []any) (transport.ClientFrame, error) {
	if result != nil {
		if destination := reflect.ValueOf(result); destination.Kind() != reflect.Pointer || destination.IsNil() {
			return transport.ClientFrame{}, &json.InvalidUnmarshalError{Type: reflect.TypeOf(result)}
		}
	}
	body := make([]json.RawMessage, len(params))
	for i, param := range params {
		raw, err := json.Marshal(param)
		if err != nil {
			return transport.ClientFrame{}, err
		}
		body[i] = raw
	}
	if err := ctx.Err(); err != nil {
		return transport.ClientFrame{}, err
	}
	select {
	case <-c.done:
		if c.err != nil {
			return transport.ClientFrame{}, c.err
		}
		return transport.ClientFrame{}, errConnectionEnded
	default:
	}
	c.next++
	return transport.ClientFrame{Type: "rpc", ID: fmt.Sprint(c.next), Method: method, Params: body}, nil
}

// await reads the reply to the call with id, decoding it into result.
func (c *Client) await(ctx context.Context, id string, result any) error {
	for {
		var frame transport.ServerFrame
		select {
		case frame = <-c.replies:
		case <-c.done:
			// websocket closes the connection when a write's context is
			// cancelled, even as the write finishes, so a cancelled call
			// can see the reader stop first.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return c.err
		case <-ctx.Done():
			// The reply may still arrive, and the next call must not read
			// it as its own; the connection ends with the abandoned call.
			c.Close()
			return ctx.Err()
		}
		if frame.ID != id {
			continue
		}
		if frame.Error != nil {
			return &Error{Code: frame.Error.Code, Message: frame.Error.Message, Dispatch: frame.Error.Dispatch}
		}
		if result == nil {
			return nil
		}
		destination := reflect.ValueOf(result)
		fresh := reflect.New(destination.Elem().Type())
		if err := json.Unmarshal(frame.Result, fresh.Interface()); err != nil {
			return err
		}
		destination.Elem().Set(fresh.Elem())
		return nil
	}
}

// LaunchID identifies the peer process that authenticated this connection.
func (c *Client) LaunchID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.launch
}

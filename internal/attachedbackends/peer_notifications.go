package attachedbackends

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/workgroup"

	"github.com/coder/websocket"
)

const (
	peerNotificationHelloTimeout = 15 * time.Second
	peerNotificationReadLimit    = 1024 * 1024
)

// PeerNotificationConn is an authenticated WebSocket stream to one paired
// computer, past its verified `hello` handshake, ready for narrow channel
// subscription (`notification:send`) and desktop presence reporting.
type PeerNotificationConn struct {
	Conn           *websocket.Conn
	BackendID      string
	BackendName    string
	LaunchID       string
	ReplayBaseline map[string]uint64
	// Leave closes when this carrier's pairing is removed, revoked, or replaced.
	Leave <-chan struct{}
}

type peerNotificationHello struct {
	Type            string                `json:"type"`
	ProtocolVersion int                   `json:"protocolVersion"`
	BackendID       string                `json:"backendId"`
	BackendName     string                `json:"backendName"`
	LaunchID        string                `json:"launchId"`
	BundleVersion   string                `json:"bundleVersion"`
	ReplayBaseline  map[string]uint64     `json:"replayBaseline"`
	Routes          []computerroute.Route `json:"routes"`
}

// DialNotificationStream opens a dedicated authenticated WebSocket to paired
// computer `id` using the carrier's rotating session and pinned TLS transport.
// The caller owns closing Conn; the connection also terminates via Leave if
// the pairing ends.
func (m *Manager) DialNotificationStream(ctx context.Context, id string) (*PeerNotificationConn, error) {
	held, err := m.carrier(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := held.checkProtocolBeforeDial(ctx); err != nil {
		return nil, err
	}
	ticket, err := held.client.Ticket(ctx)
	if err != nil {
		if !held.ended(err) && ctx.Err() == nil && deviceclient.IsUnreachable(err) {
			held.markUnreachable(err)
		}
		return nil, err
	}
	address, err := held.client.DialURL(ticket)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{
		Transport: held.client.RoundTripper(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("computer redirects are refused")
		},
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, peerNotificationHelloTimeout)
	var cancelWG workgroup.Group
	if held.leaveCh != nil {
		cancelWG.Go(func() {
			select {
			case <-held.leaveCh:
				dialCancel()
			case <-dialCtx.Done():
			}
		})
	}
	conn, response, err := websocket.Dial(dialCtx, address, &websocket.DialOptions{HTTPClient: httpClient})
	dialCancel()
	cancelWG.Wait()
	if err != nil {
		var dialErr error
		var requestError *url.Error
		if errors.As(err, &requestError) {
			dialErr = fmt.Errorf("could not connect to the paired computer: %w", requestError.Err)
		} else if response != nil {
			dialErr = fmt.Errorf("the paired computer refused the connection (HTTP %d)", response.StatusCode)
		} else {
			dialErr = errors.New("could not connect to the paired computer")
		}
		if response == nil && ctx.Err() == nil {
			held.markUnreachable(dialErr)
		}
		return nil, dialErr
	}
	conn.SetReadLimit(peerNotificationReadLimit)

	helloCtx, cancel := context.WithTimeout(ctx, peerNotificationHelloTimeout)
	_, raw, readErr := conn.Read(helloCtx)
	cancel()
	if readErr != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return nil, fmt.Errorf("read paired computer hello: %w", readErr)
	}
	var hello peerNotificationHello
	if err := json.Unmarshal(raw, &hello); err != nil || hello.Type != "hello" {
		_ = conn.Close(websocket.StatusProtocolError, "expected hello")
		return nil, errors.New("paired computer did not open with a valid hello frame")
	}
	if hello.BackendID != held.client.Session().BackendID {
		_ = conn.Close(websocket.StatusPolicyViolation, "backend identity mismatch")
		return nil, errors.New("paired computer identity changed")
	}
	if mismatch := held.recordProtocol(hello.ProtocolVersion, hello.BundleVersion); mismatch != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "protocol mismatch")
		return nil, mismatch
	}
	if err := held.client.ObserveComputerRoutes(ctx, hello.BackendID, hello.Routes); err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return nil, err
	}
	held.reached()

	name := held.client.Session().DisplayName()
	if name == "" {
		name = hello.BackendName
	}
	return &PeerNotificationConn{
		Conn:           conn,
		BackendID:      hello.BackendID,
		BackendName:    name,
		LaunchID:       hello.LaunchID,
		ReplayBaseline: hello.ReplayBaseline,
		Leave:          held.leaveCh,
	}, nil
}

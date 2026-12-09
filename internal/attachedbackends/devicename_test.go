package attachedbackends

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/transport"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestDeviceNameSyncChecksPeerAndPersistsOnlySuccess(t *testing.T) {
	remotetest.Require(t)
	for _, tc := range []struct {
		name, peer                  string
		capability, refuse, success bool
	}{
		{"success", "peer", true, false, true}, {"rename during failure", "peer", true, false, true}, {"rename while finishing", "peer", true, false, true}, {"wrong identity", "other", true, false, false},
		{"old peer", "peer", false, false, false}, {"refusal", "peer", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var renamed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/auth/ticket" {
					writeTestJSON(t, w, map[string]string{"ticket": "test"})
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() {
					if err := conn.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
						t.Errorf("close websocket: %v", err)
					}
				}()
				ctx, cancel := context.WithTimeout(r.Context(), time.Second)
				defer cancel()
				caps := []string{}
				if tc.capability {
					caps = append(caps, transport.CapabilityDeviceName)
				}
				if wsjson.Write(ctx, conn, map[string]any{"type": "hello", "backendId": tc.peer, "protocolVersion": transport.ProtocolVersion, "capabilities": caps}) != nil {
					return
				}
				var frame transport.ClientFrame
				if wsjson.Read(ctx, conn, &frame) != nil {
					return
				}
				call := calls.Add(1)
				if frame.Method != "UpdateClientDeviceName" || len(frame.Params) != 2 {
					t.Error("wrong RPC")
				}
				var name string
				if err := json.Unmarshal(frame.Params[0], &name); err != nil {
					t.Errorf("decode name param: %v", err)
				}
				expected := "Studio"
				failingRename := tc.name == "rename during failure" && call == 1
				if failingRename {
					expected = "Previous"
					renamed.Store(true)
				}
				if name != expected {
					t.Errorf("name=%q, want %q", name, expected)
				}
				response := map[string]any{"type": "rpc", "id": frame.ID, "result": nil}
				if tc.refuse || failingRename {
					response["error"] = map[string]string{"code": "denied", "message": "denied"}
				}
				if err := wsjson.Write(ctx, conn, response); err != nil {
					t.Errorf("write rpc response: %v", err)
				}
			}))
			defer server.Close()
			manager, dir := newManager(t)
			seed(t, dir, deviceclient.Session{BackendID: "peer", Endpoint: server.URL, SessionID: "session", Credential: "credential", Label: "old", Nickname: "my override", ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli()})
			c, err := manager.carrier(context.Background(), "peer")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if tc.name == "rename during failure" {
				c.labelGetter = func() (string, error) {
					if renamed.Load() {
						return "Studio", nil
					}
					return "Previous", nil
				}
				c.syncDeviceName()
				for c.client.Session().Label != "Studio" || c.nameSync.Load() {
					select {
					case <-ctx.Done():
						t.Fatal("lost newer name after failed RPC")
					case <-time.After(time.Millisecond):
					}
				}
				if calls.Load() != 2 {
					t.Fatalf("calls=%d, want failed old name then new name", calls.Load())
				}
			} else if tc.name == "rename while finishing" {
				var first atomic.Bool
				c.labelGetter = func() (string, error) {
					if first.CompareAndSwap(false, true) {
						// A rename notification arrives while the worker is
						// deciding that its previous name needs no update.
						c.syncDeviceName()
						return "old", nil
					}
					return "Studio", nil
				}
				c.syncDeviceName()
				for c.client.Session().Label != "Studio" || c.nameSync.Load() {
					select {
					case <-ctx.Done():
						t.Fatal("lost a rename at worker completion")
					case <-time.After(time.Millisecond):
					}
				}
			} else {
				err = c.sendDeviceName(ctx, "Studio")
				if (err == nil) != tc.success {
					t.Fatalf("success=%v error=%v", tc.success, err)
				}
			}
			got, err := deviceclient.LoadSession(dir, "peer")
			if err != nil {
				t.Fatal(err)
			}
			want := "old"
			if tc.success {
				want = "Studio"
			}
			if got.Label != want || got.Nickname != "my override" || got.Credential != "credential" {
				t.Fatalf("profile=%+v", got)
			}
			if !tc.capability || tc.peer != "peer" {
				if calls.Load() != 0 {
					t.Fatal("mutated unverified peer")
				}
			}
		})
	}
}

// A name sync started after shutdown begins ends without a successor, even
// though the name it would send stays unsynced.
func TestDeviceNameSyncAfterBeginCloseDoesNotRespawn(t *testing.T) {
	manager, dir := newManager(t)
	seed(t, dir, deviceclient.Session{BackendID: "peer", Endpoint: "http://127.0.0.1:1", SessionID: "session", Credential: "credential", Label: "old", ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli()})
	c, err := manager.carrier(t.Context(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	c.labelGetter = func() (string, error) {
		reads.Add(1)
		return "Studio", nil
	}
	manager.BeginClose()
	c.syncDeviceName()
	// A worker that starts a successor before it leaves keeps the group
	// busy for good, so the join is the oracle.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := c.wg.WaitContext(ctx); err != nil {
		t.Fatalf("name sync still running after shutdown began (%d label reads): %v", reads.Load(), err)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("label reads = %d after shutdown began, want 0", got)
	}
	if c.nameSync.Load() {
		t.Fatal("name sync still marked running")
	}
}

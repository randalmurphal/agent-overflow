package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/eventchan"
)

type bridgeContractStub struct{}

func (*bridgeContractStub) GetServiceUpdateStatus() (map[string]any, error) {
	return map[string]any{"phase": "idle"}, nil
}

// The App asks this of a device with no terminal (requireComputerControl).
func (*bridgeContractStub) RequestServiceUpdate(ctx context.Context, _ string) (string, error) {
	if !StepUpProvenFromContext(ctx) {
		return "", StepUpRequired("installing a different version of this backend")
	}
	return "accepted", nil
}

// TestBridgeWireContract pins the HTTP, WebSocket handshake, raw RPC envelope,
// step-up refusal, bridge event channel policies, and advertised capability
// surface that cross ProtocolVersion boundaries (docs/specs/remote-access.md §9).
func TestBridgeWireContract(t *testing.T) {
	t.Parallel()

	t.Run("healthz", func(t *testing.T) {
		t.Parallel()
		f := newServerFixtureWith(t, func(cfg *Config) {
			cfg.Version = "0.1.0"
			cfg.BackendIdentity = func() (string, string) { return "backend-uuid-1", "gen-1" }
			cfg.AuthEndpoints = &recoveryAuthEndpoints{stubAuth: &stubAuth{passkeys: true}}
		})
		resp, err := http.Get("http://" + f.srv.Addr() + HealthPath)
		if err != nil {
			t.Fatalf("GET %s: %v", HealthPath, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", HealthPath, resp.StatusCode)
		}
		if got := resp.Header.Get(RefreshRecoveryHeader); got != "1" {
			t.Errorf("%s header = %q, want %q", RefreshRecoveryHeader, got, "1")
		}
		var raw map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			t.Fatalf("decode %s: %v", HealthPath, err)
		}
		wantKeys := []string{"backendId", "passkeysAvailable", "protocolVersion", "version"}
		gotKeys := sortedMapKeys(raw)
		if !slices.Equal(gotKeys, wantKeys) {
			t.Errorf("%s JSON keys = %v, want %v", HealthPath, gotKeys, wantKeys)
		}
		if got, _ := raw["protocolVersion"].(float64); int(got) != ProtocolVersion {
			t.Errorf("%s protocolVersion = %v, want %d", HealthPath, raw["protocolVersion"], ProtocolVersion)
		}
		if raw["backendId"] != "backend-uuid-1" {
			t.Errorf("%s backendId = %v, want backend-uuid-1", HealthPath, raw["backendId"])
		}
		if raw["version"] != "0.1.0" {
			t.Errorf("%s version = %v, want 0.1.0", HealthPath, raw["version"])
		}
		if raw["passkeysAvailable"] != true {
			t.Errorf("%s passkeysAvailable = %v, want true", HealthPath, raw["passkeysAvailable"])
		}
	})

	t.Run("hello frame", func(t *testing.T) {
		t.Parallel()
		bf := newBundleFixture(t, true)
		f := newServerFixtureWith(t, func(cfg *Config) {
			cfg.BackendIdentity = func() (string, string) { return "backend-uuid-1", "gen-1" }
			cfg.Bundle = bf.spa
		})
		conn := f.dial(t)
		rawBytes := readFirstFrame(t, conn)
		var raw map[string]any
		if err := json.Unmarshal(rawBytes, &raw); err != nil {
			t.Fatalf("decode hello frame: %v", err)
		}
		if raw["type"] != frameTypeHello {
			t.Fatalf("first frame type = %v, want %q", raw["type"], frameTypeHello)
		}
		if got, _ := raw["protocolVersion"].(float64); int(got) != ProtocolVersion {
			t.Errorf("hello protocolVersion = %v, want %d", raw["protocolVersion"], ProtocolVersion)
		}
		for _, required := range []string{
			"type",
			"protocolVersion",
			"capabilities",
			"backendId",
			"serverTimeMs",
			"launchId",
			"replayBaseline",
			"bundleId",
			"bundleVersion",
			"minShellBuild",
		} {
			if _, ok := raw[required]; !ok {
				t.Errorf("hello frame missing required cross-version field %q (got keys: %v)", required, sortedMapKeys(raw))
			}
		}
		if raw["backendId"] != "backend-uuid-1" {
			t.Errorf("hello backendId = %v, want backend-uuid-1", raw["backendId"])
		}
	})

	t.Run("bridge rpc envelope and step-up refusal", func(t *testing.T) {
		t.Parallel()
		// Pin raw JSON request keys (type, id, methodId, params, stepUpToken),
		// raw success envelope keys (type, id, result), and the raw step-up
		// refusal envelope (error.code == "step_up_required").
		d := NewDispatcher()
		if _, err := d.Register(&bridgeContractStub{}, RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
			t.Fatalf("register bridgeContractStub: %v", err)
		}

		f := newAdmissionFixtureWith(t, func(cfg *Config) {
			cfg.Dispatcher = d
			cfg.StepUpProof = func(sessionID, token string) bool {
				return sessionID == admissionSessionID && token == "valid-stepup"
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws://"+f.remote+"/ws?token=admission-token",
			&websocket.DialOptions{HTTPHeader: sessionHeader()})
		if err != nil {
			t.Fatalf("dial remote bridge socket: %v", err)
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		readFrameOfType(t, conn, frameTypeHello)

		sendRaw := func(rawReq string) map[string]any {
			t.Helper()
			if err := conn.Write(ctx, websocket.MessageText, []byte(rawReq)); err != nil {
				t.Fatalf("write raw rpc frame: %v", err)
			}
			for {
				_, rawResp, err := conn.Read(ctx)
				if err != nil {
					t.Fatalf("read raw rpc response: %v", err)
				}
				var msg map[string]any
				if err := json.Unmarshal(rawResp, &msg); err != nil {
					t.Fatalf("decode response frame: %v", err)
				}
				if msg["type"] == frameTypePing {
					continue
				}
				return msg
			}
		}

		// 1. Bridge status read by numeric methodId returns {type, id, result}.
		okResp := sendRaw(`{"type":"rpc","id":"b1","methodId":2230314013,"params":[]}`)
		if okResp["type"] != "rpc" || okResp["id"] != "b1" {
			t.Fatalf("unexpected bridge ok envelope: %v", okResp)
		}
		if _, hasErr := okResp["error"]; hasErr {
			t.Fatalf("unexpected error on GetServiceUpdateStatus: %v", okResp["error"])
		}
		resMap, _ := okResp["result"].(map[string]any)
		if resMap["phase"] != "idle" {
			t.Fatalf("unexpected GetServiceUpdateStatus result: %v", okResp["result"])
		}

		// 2. A bridge RPC whose method asks for a proof, without stepUpToken,
		// returns step_up_required. A noremote build refuses the method first.
		wantRefusal := "step_up_required"
		if !buildvariant.RemoteAccess {
			wantRefusal = "method_error"
		}
		refused := sendRaw(`{"type":"rpc","id":"b2","methodId":3093237072,"params":["v0.1.0"]}`)
		if refused["type"] != "rpc" || refused["id"] != "b2" {
			t.Fatalf("unexpected bridge refusal envelope: %v", refused)
		}
		errObj, _ := refused["error"].(map[string]any)
		if errObj["code"] != wantRefusal {
			t.Fatalf("RequestServiceUpdate without stepUpToken error.code = %v, want %q (full error: %v)", errObj["code"], wantRefusal, errObj)
		}
		if _, hasMsg := errObj["message"].(string); !hasMsg {
			t.Fatalf("%s error missing message string: %v", wantRefusal, errObj)
		}

		// 3. Same bridge RPC with raw stepUpToken key succeeds in remote-capable
		// builds, and reaches refuseRemoteOnly (method_error) in noremote builds.
		accepted := sendRaw(`{"type":"rpc","id":"b3","methodId":3093237072,"params":["v0.1.0"],"stepUpToken":"valid-stepup"}`)
		if buildvariant.RemoteAccess {
			if _, hasErr := accepted["error"]; hasErr {
				t.Fatalf("RequestServiceUpdate with valid stepUpToken failed: %v", accepted["error"])
			}
			if accepted["result"] != "accepted" {
				t.Fatalf("RequestServiceUpdate result = %v, want accepted", accepted["result"])
			}
		} else {
			noRemoteErr, _ := accepted["error"].(map[string]any)
			if noRemoteErr["code"] != "method_error" {
				t.Fatalf("noremote RequestServiceUpdate with stepUpToken error.code = %v, want method_error", noRemoteErr["code"])
			}
		}
	})

	t.Run("bridge event channels", func(t *testing.T) {
		t.Parallel()
		// service:update-status and service:update-outcome are the two event
		// channels admitted across a peer-outdated protocol mismatch.
		want := map[eventchan.Channel]ChannelPolicy{
			eventchan.ServiceUpdateStatus: {
				Channel:   eventchan.ServiceUpdateStatus,
				Audience:  AudienceAny,
				Retention: RetentionLatestOnly,
				Scope:     ScopeAccessAdmin,
			},
			eventchan.ServiceUpdateOutcome: {
				Channel:   eventchan.ServiceUpdateOutcome,
				Audience:  AudienceAny,
				Retention: RetentionLatestOnly,
				Scope:     ScopeAccessAdmin,
			},
		}
		if string(eventchan.ServiceUpdateStatus) != "service:update-status" {
			t.Errorf("ServiceUpdateStatus = %q, want service:update-status", eventchan.ServiceUpdateStatus)
		}
		if string(eventchan.ServiceUpdateOutcome) != "service:update-outcome" {
			t.Errorf("ServiceUpdateOutcome = %q, want service:update-outcome", eventchan.ServiceUpdateOutcome)
		}
		for ch, exp := range want {
			got, ok := channelPolicyIndex[string(ch)]
			if !ok {
				t.Errorf("bridge channel %q missing from channelPolicyIndex", ch)
				continue
			}
			if got.Audience != exp.Audience || got.Retention != exp.Retention || got.Scope != exp.Scope {
				t.Errorf("bridge channel %q policy changed: got {Audience:%v Retention:%v Scope:%v}, want {Audience:%v Retention:%v Scope:%v}",
					ch, got.Audience, got.Retention, got.Scope, exp.Audience, exp.Retention, exp.Scope)
			}
		}
	})

	t.Run("advertised capabilities closed set", func(t *testing.T) {
		t.Parallel()
		// Behavioral check over all 8 deployment flag combinations: hello
		// advertises ONLY the 3 live deployment capabilities and zero
		// pre-0.1.0 version-skew flags.
		allowed := map[string]bool{
			CapabilityBrowser:              true,
			CapabilityConversationTransfer: true,
			CapabilityFilePreview:          true,
		}
		for _, browser := range []bool{false, true} {
			for _, transfers := range []bool{false, true} {
				for _, previews := range []bool{false, true} {
					browserFlag := browser
					caps := advertisedCapabilities(func() bool { return browserFlag }, transfers, previews)
					if caps == nil {
						t.Errorf("advertisedCapabilities(%v,%v,%v) returned nil, want non-nil slice", browser, transfers, previews)
					}
					for _, c := range caps {
						if !allowed[c] {
							t.Errorf("advertisedCapabilities(%v,%v,%v) emitted unauthorized capability %q", browser, transfers, previews, c)
						}
					}
					if slices.Contains(caps, CapabilityBrowser) != browser {
						t.Errorf("browser=%v mismatch in %v", browser, caps)
					}
					if slices.Contains(caps, CapabilityConversationTransfer) != transfers {
						t.Errorf("transfers=%v mismatch (conversation) in %v", transfers, caps)
					}
					if slices.Contains(caps, CapabilityFilePreview) != previews {
						t.Errorf("previews=%v mismatch in %v", previews, caps)
					}
				}
			}
		}
	})

	t.Run("GET /auth/token recovery probe", func(t *testing.T) {
		t.Parallel()
		f := newServerFixtureWith(t, func(cfg *Config) {
			cfg.AuthEndpoints = &recoveryAuthEndpoints{stubAuth: &stubAuth{}}
		})
		resp, err := http.Get("http://" + f.srv.Addr() + AuthTokenPath)
		if err != nil {
			t.Fatalf("GET %s: %v", AuthTokenPath, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s status = %d, want 405", AuthTokenPath, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != http.MethodPost {
			t.Errorf("GET %s Allow = %q, want %q", AuthTokenPath, got, http.MethodPost)
		}
		if got := resp.Header.Get(RefreshRecoveryHeader); got != "1" {
			t.Errorf("GET %s %s = %q, want %q", AuthTokenPath, RefreshRecoveryHeader, got, "1")
		}
	})

	t.Run("bundle routes", func(t *testing.T) {
		t.Parallel()
		bf := newBundleFixture(t, true)

		// Unauthenticated callers receive unfingerprintable 404 on both routes.
		for _, path := range []string{"/bundle/manifest.json", "/bundle/archive.zip"} {
			resp := bf.get(t, path, "", "")
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("unauthenticated GET %s status = %d, want 404", path, resp.StatusCode)
			}
		}

		// Authenticated paired sessions receive the manifest JSON contract and zip archive.
		mResp := bf.get(t, "/bundle/manifest.json", "sess-1", "")
		defer func() { _ = mResp.Body.Close() }()
		if mResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /bundle/manifest.json status = %d, want 200", mResp.StatusCode)
		}
		var manifest map[string]any
		if err := json.NewDecoder(mResp.Body).Decode(&manifest); err != nil {
			t.Fatalf("decode manifest: %v", err)
		}
		for _, required := range []string{"id", "version", "minShellBuild", "files"} {
			if _, ok := manifest[required]; !ok {
				t.Errorf("bundle manifest missing required field %q (got keys: %v)", required, sortedMapKeys(manifest))
			}
		}

		aResp := bf.get(t, "/bundle/archive.zip", "sess-1", "")
		defer func() { _ = aResp.Body.Close() }()
		if aResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /bundle/archive.zip status = %d, want 200", aResp.StatusCode)
		}
		if got := aResp.Header.Get("Content-Type"); got != "application/zip" {
			t.Errorf("GET /bundle/archive.zip Content-Type = %q, want application/zip", got)
		}
	})
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

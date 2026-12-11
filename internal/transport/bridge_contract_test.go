package transport

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

// TestBridgeWireContract pins the HTTP and WebSocket handshake endpoints that
// cross ProtocolVersion boundaries: /healthz, opening WebSocket hello, the
// GET /auth/token refresh-recovery probe, and /bundle/* manifest & archive
// routes (docs/specs/remote-access.md §9).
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
		conn := bf.dial(t)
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
			"serverTimeMs",
			"launchId",
			"bundleId",
			"bundleVersion",
			"minShellBuild",
		} {
			if _, ok := raw[required]; !ok {
				t.Errorf("hello frame missing required cross-version field %q (got keys: %v)", required, sortedMapKeys(raw))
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

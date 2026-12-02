package forgeapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestNewRefusesUnsafeConstruction(t *testing.T) {
	t.Parallel()
	real := &testSource{tokens: []string{testSecret}}
	for name, opts := range map[string]Options{
		"isolated base with a real token source": {Version: "v", Isolated: &Isolated{BaseURL: "http://[::1]:1", Token: "fixed"}, TokenSource: real},
		"isolated without a fake":                {Version: "v", Isolated: &Isolated{}},
		"isolated base that is not http":         {Version: "v", Isolated: &Isolated{BaseURL: "ftp://x", Token: "fixed"}},
		"no token source":                        {Version: "v"},
		"no version":                             {TokenSource: real},
	} {
		if s, err := New(opts); err == nil || s != nil {
			t.Errorf("%s: New = %v, %v; want a construction error", name, s, err)
		}
	}
	if real.readCount() != 0 {
		t.Fatalf("a refused construction read %d tokens", real.readCount())
	}
	live, err := New(Options{Version: "v", TokenSource: real})
	if err != nil || live.Isolated() {
		t.Fatalf("production New = %v isolated %v", err, live != nil && live.Isolated())
	}
	live.Close()
}

func TestGitLabBaseFromGlabConfig(t *testing.T) {
	t.Parallel()
	var got seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.record(r)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	apiHost := strings.TrimPrefix(srv.URL, "http://")
	for _, tc := range []struct {
		info   SourceInfo
		header string
		want   string
	}{
		{SourceInfo{Header: AuthPrivateToken, APIHost: apiHost, APIProtocol: "http"}, "Private-Token", testSecret},
		{SourceInfo{Header: AuthBearer, APIHost: apiHost, APIProtocol: "http"}, "Authorization", "Bearer " + testSecret},
	} {
		s, err := New(Options{Version: "test", TokenSource: &testSource{tokens: []string{testSecret}, info: tc.info}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.GitLab("gl.example").Do(t.Context(), Request{Path: "version"}); err != nil {
			t.Fatal(err)
		}
		s.Close()
		req, _ := got.last()
		if req.URL.Path != "/api/v4/version" || req.Header.Get(tc.header) != tc.want {
			t.Fatalf("request %s headers %v", req.URL.Path, req.Header)
		}
	}
	s, err := New(Options{Version: "test", TokenSource: &testSource{tokens: []string{testSecret}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rest, gql, err := s.defaultBase(ForgeGitHub, "github.com", SourceInfo{})
	if err != nil || rest.String() != "https://api.github.com/" || gql.String() != "https://api.github.com/graphql" {
		t.Fatalf("github.com bases = %v %v", rest, gql)
	}
	rest, gql, err = s.defaultBase(ForgeGitHub, "acme.ghe.com", SourceInfo{})
	if err != nil || rest.String() != "https://api.acme.ghe.com/" || gql.String() != "https://api.acme.ghe.com/graphql" {
		t.Fatalf("GHE.com tenant bases = %v %v (err %v)", rest, gql, err)
	}
	rest, gql, _ = s.defaultBase(ForgeGitHub, "ghe.example:8443", SourceInfo{})
	if rest.String() != "https://ghe.example:8443/api/v3/" || gql.String() != "https://ghe.example:8443/api/graphql" {
		t.Fatalf("GHE bases = %v %v", rest, gql)
	}
	rest, gql, _ = s.defaultBase(ForgeGitLab, "gl.example:8443", SourceInfo{})
	if rest.String() != "https://gl.example:8443/api/v4/" || gql.String() != "https://gl.example:8443/api/graphql" {
		t.Fatalf("GitLab default bases = %v %v", rest, gql)
	}
	rest, gql, _ = s.defaultBase(ForgeGitLab, "gitlab.example", SourceInfo{APIProtocol: "http", APIHost: "API.Example:8080"})
	if rest.String() != "http://api.example:8080/api/v4/" || gql.String() != "http://api.example:8080/api/graphql" {
		t.Fatalf("GitLab api_host bases = %v %v", rest, gql)
	}
	if _, _, err := s.defaultBase(ForgeGitLab, "gl.example", SourceInfo{APIProtocol: "ftp"}); err == nil {
		t.Fatal("an ftp api_protocol was accepted")
	}
}

func TestGitHubHostClassificationAndAuthorization(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"acme.ghe.com", "My-Corp1.GHE.COM"} {
		if !IsGitHubTenancyHost(host) || !IsGitHubCloudHost(host) {
			t.Errorf("host %q: want tenancy + cloud", host)
		}
	}
	for _, host := range []string{
		"github.com",
		"ghe.com",
		"api.acme.ghe.com",
		"ssh.acme.ghe.com",
		"raw.acme.ghe.com",
		"acme.ghe.com:8443",
		"-bad.ghe.com",
		"bad-.ghe.com",
		"github.acme.corp",
		"",
	} {
		if IsGitHubTenancyHost(host) {
			t.Errorf("IsGitHubTenancyHost(%q) = true, want false", host)
		}
	}
	if !IsGitHubCloudHost("github.com") || IsGitHubCloudHost("github.com:8443") || IsGitHubCloudHost("github.acme.corp") {
		t.Fatal("IsGitHubCloudHost mismatch")
	}

	s, err := New(Options{Version: "test", TokenSource: &testSource{tokens: []string{testSecret}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	tenant := s.GitHub("acme.ghe.com")
	rest, gql, err := s.defaultBase(ForgeGitHub, "acme.ghe.com", SourceInfo{})
	if err != nil {
		t.Fatal(err)
	}
	tenant.rest, tenant.graphQL = rest, gql

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://api.acme.ghe.com/repos/o/r", true},
		{"https://api.acme.ghe.com/graphql", true},
		{"https://acme.ghe.com/user-attachments/assets/1", true},
		{"http://acme.ghe.com/user-attachments/assets/1", false},   // HTTPS-to-HTTP downgrade refused
		{"http://api.acme.ghe.com/repos/o/r", false},               // HTTPS-to-HTTP downgrade refused
		{"https://objects.githubusercontent.com/signed", false},    // foreign host refused
		{"https://github.com/user-attachments/assets/1", false},    // public github.com refused for tenant
		{"https://other.ghe.com/user-attachments/assets/1", false}, // other tenant refused
	} {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.raw, err)
		}
		if got := tenant.authorizes(u); got != tc.want {
			t.Errorf("tenant.authorizes(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestCredentialRotationReconfiguresDestinationAndBlocksOldGateway(t *testing.T) {
	t.Parallel()
	var oldGotNewToken bool
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Private-Token") == "tok-new" {
			oldGotNewToken = true
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer oldSrv.Close()

	var newHits int
	var newGotToken string
	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newHits++
		newGotToken = r.Header.Get("Private-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer newSrv.Close()

	oldHost := strings.TrimPrefix(oldSrv.URL, "http://")
	newHost := strings.TrimPrefix(newSrv.URL, "http://")
	reads := 0
	src := &funcTokenSource{fn: func(_ context.Context, _, _ string) ([]byte, SourceInfo, error) {
		reads++
		if reads == 1 {
			return []byte("tok-old"), SourceInfo{Header: AuthPrivateToken, APIProtocol: "http", APIHost: oldHost}, nil
		}
		return []byte("tok-new"), SourceInfo{Header: AuthPrivateToken, APIProtocol: "http", APIHost: newHost}, nil
	}}
	svc, err := New(Options{Version: "test", TokenSource: src})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	client := svc.GitLab("gl.example")
	resp, err := client.Do(t.Context(), Request{Path: "user"})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Do after rotation = %+v, %v", resp, err)
	}
	if newHits != 1 || newGotToken != "tok-new" {
		t.Fatalf("new gateway hits=%d token=%q, want 1 tok-new", newHits, newGotToken)
	}
	// A stale URL targeting the former gateway must no longer be authorized.
	oldURL, _ := url.Parse(oldSrv.URL + "/api/v4/user")
	if client.authorizes(oldURL) {
		t.Fatal("former gateway URL remained authorized after rotation")
	}
	if oldGotNewToken {
		t.Fatal("former gateway received rotated gateway's token")
	}
}

func TestZeroTokenWipesCachedCredentialAndForcesReread(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	srvHost := strings.TrimPrefix(srv.URL, "http://")
	var reads int
	src := &funcTokenSource{fn: func(_ context.Context, _, _ string) ([]byte, SourceInfo, error) {
		reads++
		if reads == 1 {
			return []byte("tok-first"), SourceInfo{Header: AuthPrivateToken, APIProtocol: "http", APIHost: srvHost}, nil
		}
		return []byte("tok-second"), SourceInfo{Header: AuthPrivateToken, APIProtocol: "http", APIHost: srvHost}, nil
	}}
	svc, err := New(Options{Version: "test", TokenSource: src})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	client := svc.GitLab("gl.example")
	if _, err := client.Do(t.Context(), Request{Path: "user"}); err != nil {
		t.Fatalf("first Do: %v", err)
	}
	if reads != 1 {
		t.Fatalf("reads after warm = %d, want 1", reads)
	}

	svc.ZeroToken(ForgeGitLab, "gl.example")
	client.credMu.RLock()
	tok, fp := client.token, client.fp
	client.credMu.RUnlock()
	if tok != nil || fp != "" {
		t.Fatalf("after ZeroToken: token=%v fp=%q, want nil and empty", tok, fp)
	}

	// Next request must re-read from TokenSource instead of reusing the zeroed token.
	if _, err := client.Do(t.Context(), Request{Path: "user"}); err != nil {
		t.Fatalf("second Do: %v", err)
	}
	if reads != 2 {
		t.Fatalf("reads after ZeroToken = %d, want 2", reads)
	}
}

type funcTokenSource struct {
	fn func(ctx context.Context, forge, host string) ([]byte, SourceInfo, error)
}

func (f *funcTokenSource) Token(ctx context.Context, forge, host string) ([]byte, SourceInfo, error) {
	return f.fn(ctx, forge, host)
}

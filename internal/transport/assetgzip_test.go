package transport

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
)

func TestWithAssetCompression(t *testing.T) {
	t.Parallel()
	jsPayload := strings.Repeat("export function hello() { return 'world'; }\n", 80)
	tinyPayload := "console.log(1);"
	modTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fsys := fstest.MapFS{
		"assets/app-abc.js": {Data: []byte(jsPayload), ModTime: modTime},
		"assets/tiny.js":    {Data: []byte(tinyPayload), ModTime: modTime},
		"assets/font.woff2": {Data: []byte(strings.Repeat("fontbytes", 200)), ModTime: modTime},
		"index.html":        {Data: []byte("<!doctype html><html><body>" + strings.Repeat("hi ", 120) + "</body></html>"), ModTime: modTime},
	}

	fileServer := http.FileServer(http.FS(fsys))
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteSecurityHeaders(w.Header(), CSPProduction)
		if r.URL.Path == "/assets/app-abc.js" {
			w.Header().Set("ETag", `"etag-js-1"`)
		}
		fileServer.ServeHTTP(w, r)
	})
	handler := withAssetCompression(inner)

	newRemoteReq := func(method, target string) *http.Request {
		req := httptest.NewRequest(method, target, nil)
		req.RemoteAddr = "192.0.2.10:54321"
		req.Host = "box.tailnet.ts.net"
		return req
	}

	t.Run("streams gzip GET, preserves inner headers and conditional/Range/HEAD semantics", func(t *testing.T) {
		req := newRemoteReq(http.MethodGet, "/assets/app-abc.js")
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status=%d", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("GET Content-Encoding=%q, want gzip", got)
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("GET missing Vary: Accept-Encoding")
		}
		if got := rec.Header().Get("ETag"); got != `W/"etag-js-1"` {
			t.Fatalf("GET ETag=%q, want weak ETag", got)
		}
		if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET lost inner security headers")
		}
		gz, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		decoded, err := io.ReadAll(gz)
		_ = gz.Close()
		if err != nil || string(decoded) != jsPayload {
			t.Fatalf("decoded mismatch: err=%v len=%d", err, len(decoded))
		}

		// Tiny asset (< minGzipBytes) stays uncompressed.
		reqTiny := newRemoteReq(http.MethodGet, "/assets/tiny.js")
		reqTiny.Header.Set("Accept-Encoding", "gzip")
		recTiny := httptest.NewRecorder()
		handler.ServeHTTP(recTiny, reqTiny)
		if recTiny.Code != http.StatusOK || recTiny.Header().Get("Content-Encoding") != "" || recTiny.Body.String() != tinyPayload {
			t.Fatalf("tiny GET status=%d ce=%q body=%q", recTiny.Code, recTiny.Header().Get("Content-Encoding"), recTiny.Body.String())
		}

		// HEAD bypasses gzip cleanly with Vary and empty body.
		reqHead := newRemoteReq(http.MethodHead, "/assets/app-abc.js")
		reqHead.Header.Set("Accept-Encoding", "gzip")
		recHead := httptest.NewRecorder()
		handler.ServeHTTP(recHead, reqHead)
		if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 || !strings.Contains(recHead.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("HEAD status=%d bodyLen=%d vary=%q", recHead.Code, recHead.Body.Len(), recHead.Header().Get("Vary"))
		}

		// Conditional 304 If-None-Match matches the weakened ETag natively via FileServer.
		req304 := newRemoteReq(http.MethodGet, "/assets/app-abc.js")
		req304.Header.Set("Accept-Encoding", "gzip")
		req304.Header.Set("If-None-Match", `W/"etag-js-1"`)
		rec304 := httptest.NewRecorder()
		handler.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
			t.Fatalf("If-None-Match status=%d bodyLen=%d, want 304 empty", rec304.Code, rec304.Body.Len())
		}

		// Conditional 412 If-Match passes through natively.
		req412 := newRemoteReq(http.MethodGet, "/assets/app-abc.js")
		req412.Header.Set("Accept-Encoding", "gzip")
		req412.Header.Set("If-Match", `"does-not-match"`)
		rec412 := httptest.NewRecorder()
		handler.ServeHTTP(rec412, req412)
		if rec412.Code != http.StatusPreconditionFailed {
			t.Fatalf("If-Match status=%d, want 412", rec412.Code)
		}

		// Range request returns 206 Partial Content uncompressed.
		reqRange := newRemoteReq(http.MethodGet, "/assets/app-abc.js")
		reqRange.Header.Set("Accept-Encoding", "gzip")
		reqRange.Header.Set("Range", "bytes=0-15")
		recRange := httptest.NewRecorder()
		handler.ServeHTTP(recRange, reqRange)
		if recRange.Code != http.StatusPartialContent || recRange.Header().Get("Content-Encoding") != "" || recRange.Body.String() != jsPayload[:16] {
			t.Fatalf("Range status=%d ce=%q body=%q", recRange.Code, recRange.Header().Get("Content-Encoding"), recRange.Body.String())
		}
	})

	t.Run("skips binary assets, q=0, and direct loopback webview while compressing tunneled loopback", func(t *testing.T) {
		reqFont := newRemoteReq(http.MethodGet, "/assets/font.woff2")
		reqFont.Header.Set("Accept-Encoding", "gzip")
		recFont := httptest.NewRecorder()
		handler.ServeHTTP(recFont, reqFont)
		if recFont.Code != http.StatusOK || recFont.Header().Get("Content-Encoding") != "" {
			t.Fatalf("woff2 status=%d ce=%q", recFont.Code, recFont.Header().Get("Content-Encoding"))
		}

		reqQ0 := newRemoteReq(http.MethodGet, "/assets/app-abc.js")
		reqQ0.Header.Set("Accept-Encoding", "gzip;q=0, identity")
		recQ0 := httptest.NewRecorder()
		handler.ServeHTTP(recQ0, reqQ0)
		if recQ0.Code != http.StatusOK || recQ0.Header().Get("Content-Encoding") != "" {
			t.Fatalf("q=0 status=%d ce=%q", recQ0.Code, recQ0.Header().Get("Content-Encoding"))
		}

		withHeaders := withAssetHeaders(handler, CSPProduction)
		reqLocal := httptest.NewRequest(http.MethodGet, "/assets/app-abc.js", nil)
		reqLocal.RemoteAddr = "127.0.0.1:41234"
		reqLocal.Host = "127.0.0.1:8080"
		reqLocal.Header.Set("Accept-Encoding", "gzip")
		recLocal := httptest.NewRecorder()
		withHeaders.ServeHTTP(recLocal, reqLocal)
		if recLocal.Code != http.StatusOK || recLocal.Header().Get("Content-Encoding") != "" || recLocal.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("direct loopback status=%d ce=%q cc=%q", recLocal.Code, recLocal.Header().Get("Content-Encoding"), recLocal.Header().Get("Cache-Control"))
		}

		reqTunnel := httptest.NewRequest(http.MethodGet, "/assets/app-abc.js", nil)
		reqTunnel.RemoteAddr = "127.0.0.1:41234"
		reqTunnel.Host = "my-box.tailnet.ts.net"
		reqTunnel.Header.Set("Accept-Encoding", "gzip")
		recTunnel := httptest.NewRecorder()
		withHeaders.ServeHTTP(recTunnel, reqTunnel)
		if recTunnel.Code != http.StatusOK || recTunnel.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(recTunnel.Header().Get("Cache-Control"), "immutable") {
			t.Fatalf("tunneled loopback status=%d ce=%q cc=%q", recTunnel.Code, recTunnel.Header().Get("Content-Encoding"), recTunnel.Header().Get("Cache-Control"))
		}
	})

	t.Run("bypasses Upgrade requests preserving http.Hijacker and DevAssetProxy bypasses wrapper", func(t *testing.T) {
		var sawHijacker bool
		upgradeTarget := withAssetCompression(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, sawHijacker = w.(http.Hijacker)
			w.WriteHeader(http.StatusSwitchingProtocols)
		}))
		req := newRemoteReq(http.MethodGet, "/")
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		upgradeTarget.ServeHTTP(&hijackableRecorder{ResponseRecorder: httptest.NewRecorder()}, req)
		if !sawHijacker {
			t.Fatalf("Upgrade request lost http.Hijacker through withAssetCompression")
		}

		var devSawHijacker atomic.Bool
		f := newServerFixtureWith(t, func(cfg *Config) {
			cfg.DevAssetProxy = true
			cfg.AssetHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Upgrade") != "" {
					_, ok := w.(http.Hijacker)
					devSawHijacker.Store(ok)
					conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
					if err != nil {
						return
					}
					_ = conn.Close(websocket.StatusNormalClosure, "hmr-ok")
					return
				}
				w.Header().Set("Content-Type", "application/javascript")
				_, _ = w.Write([]byte(jsPayload))
			})
		})
		conn, _, err := websocket.Dial(context.Background(), "ws://"+f.srv.Addr()+"/", nil)
		if err != nil {
			t.Fatalf("DevAssetProxy WS upgrade on / failed: %v", err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
		if !devSawHijacker.Load() {
			t.Fatalf("DevAssetProxy did not expose http.Hijacker")
		}
		resp, err := http.Get("http://" + f.srv.Addr() + "/assets/app-abc.js")
		if err != nil {
			t.Fatalf("DevAssetProxy GET failed: %v", err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("DevAssetProxy compressed dev asset: Content-Encoding=%q", got)
		}
	})
}

type hijackableRecorder struct {
	*httptest.ResponseRecorder
}

func (h *hijackableRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, nil
}

func TestPairedRemoteSessionOverLoopbackNegotiatesWSCompression(t *testing.T) {
	t.Parallel()
	dialURL := func(t *testing.T, url string) string {
		t.Helper()
		conn, resp, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			t.Fatalf("websocket.Dial(%s): %v", url, err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return resp.Header.Get("Sec-WebSocket-Extensions")
	}

	for _, viaTicket := range []bool{false, true} {
		mode := "cookie-resolve"
		if viaTicket {
			mode = "ws-ticket"
		}
		t.Run("paired remote session over loopback enables permessage-deflate ("+mode+")", func(t *testing.T) {
			f := newServerFixtureWith(t, func(cfg *Config) {
				cfg.Sessions = &testSessionAuthority{
					resolveResult: func(*http.Request) SessionAuthResult {
						return SessionAuthResult{
							SessionID:    "paired-sess-1",
							Outcome:      SessionAuthAdmitted,
							LocalChannel: false,
							LoopbackOnly: false,
						}
					},
					check: func(string) SessionStatus {
						return SessionStatus{Scopes: []string{"threads:read"}, LocalChannel: false, LoopbackOnly: false}
					},
				}
			})
			url := "ws://" + f.srv.Addr() + "/ws?token=test-token"
			if viaTicket {
				ticket, err := f.srv.wsTickets.mint("paired-sess-1")
				if err != nil {
					t.Fatalf("mint ws ticket: %v", err)
				}
				url = "ws://" + f.srv.Addr() + "/ws?" + WSTicketParam + "=" + ticket
			}
			ext := dialURL(t, url)
			if !strings.Contains(ext, "permessage-deflate") {
				t.Fatalf("Sec-WebSocket-Extensions = %q, want permessage-deflate for paired remote session over loopback (%s)", ext, mode)
			}
		})

		t.Run("local host loopback session stays uncompressed ("+mode+")", func(t *testing.T) {
			f := newServerFixtureWith(t, func(cfg *Config) {
				cfg.Sessions = &testSessionAuthority{
					resolveResult: func(*http.Request) SessionAuthResult {
						return SessionAuthResult{
							SessionID:    "local-sess-1",
							Outcome:      SessionAuthAdmitted,
							LocalChannel: true,
							LoopbackOnly: true,
						}
					},
					check: func(string) SessionStatus {
						return SessionStatus{Scopes: []string{"threads:read"}, LocalChannel: true, LoopbackOnly: true}
					},
				}
			})
			url := "ws://" + f.srv.Addr() + "/ws?token=test-token"
			if viaTicket {
				ticket, err := f.srv.wsTickets.mint("local-sess-1")
				if err != nil {
					t.Fatalf("mint ws ticket: %v", err)
				}
				url = "ws://" + f.srv.Addr() + "/ws?" + WSTicketParam + "=" + ticket
			}
			ext := dialURL(t, url)
			if strings.Contains(ext, "permessage-deflate") {
				t.Fatalf("Sec-WebSocket-Extensions = %q, want uncompressed for local host loopback session (%s)", ext, mode)
			}
		})
	}
}

package transport

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"agent-overflow/internal/loopback"
)

const minGzipBytes = 256

var gzipWriterPool = sync.Pool{
	New: func() any {
		gz, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return gz
	},
}

// isLocalLoopbackAssetRequest distinguishes the local embedded webview and
// direct localhost browser sessions from remote paired devices arriving over
// a loopback reverse proxy carrying an external Host (e.g. Tailscale Serve or
// Cloudflare Tunnel).
func isLocalLoopbackAssetRequest(r *http.Request) bool {
	if !loopback.PeerAddress(r.RemoteAddr) {
		return false
	}
	// Empty Host only occurs in synthetic httptest requests with no Host header;
	// real HTTP/1.1+ requests always carry Host.
	return r.Host == "" || loopback.HostHeader(r.Host)
}

func isCompressibleAssetPath(p string) bool {
	if p == "" || p == "/" || strings.HasSuffix(p, "/") {
		return true
	}
	switch strings.ToLower(path.Ext(p)) {
	case ".js", ".mjs", ".css", ".html", ".htm", ".svg", ".json", ".wasm", ".txt", ".map":
		return true
	default:
		return false
	}
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		enc := part
		q := 1.0
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			enc = strings.TrimSpace(part[:semi])
			for _, param := range strings.Split(part[semi+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(strings.ToLower(param), "q=") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
						q = parsed
					}
				}
			}
		}
		if strings.EqualFold(enc, "gzip") && q > 0 {
			return true
		}
	}
	return false
}

func appendVaryAcceptEncoding(h http.Header) {
	for _, existing := range h.Values("Vary") {
		for _, token := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func weakenETag(etag string) string {
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return etag
	}
	return "W/" + etag
}

type gzipResponseWriter struct {
	w             http.ResponseWriter
	status        int
	headerWritten bool
	passThrough   bool
	buf           bytes.Buffer
	gz            *gzip.Writer
}

func (g *gzipResponseWriter) Header() http.Header { return g.w.Header() }

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.w }

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.headerWritten {
		return
	}
	g.status = code
	if code != http.StatusOK || g.w.Header().Get("Content-Encoding") != "" {
		g.passThrough = true
		g.headerWritten = true
		g.w.WriteHeader(code)
	}
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if g.passThrough {
		return g.w.Write(p)
	}
	if g.gz != nil {
		return g.gz.Write(p)
	}
	if g.status == 0 {
		g.status = http.StatusOK
	}
	if g.w.Header().Get("Content-Encoding") != "" {
		g.passThrough = true
		g.headerWritten = true
		g.w.WriteHeader(g.status)
		return g.w.Write(p)
	}
	if g.buf.Len()+len(p) < minGzipBytes {
		return g.buf.Write(p)
	}
	h := g.w.Header()
	if h.Get("Content-Type") == "" {
		var sample [512]byte
		n := copy(sample[:], g.buf.Bytes())
		n += copy(sample[n:], p)
		h.Set("Content-Type", http.DetectContentType(sample[:n]))
	}
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	if etag := h.Get("ETag"); etag != "" {
		h.Set("ETag", weakenETag(etag))
	}
	h.Set("Content-Encoding", "gzip")
	g.headerWritten = true
	g.w.WriteHeader(g.status)

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.w)
	g.gz = gz
	if g.buf.Len() > 0 {
		if _, err := gz.Write(g.buf.Bytes()); err != nil {
			return 0, err
		}
		g.buf.Reset()
	}
	return gz.Write(p)
}

func (g *gzipResponseWriter) finish(completed bool) {
	if g.gz != nil {
		gz := g.gz
		g.gz = nil
		if completed && gz.Close() == nil {
			gzipWriterPool.Put(gz)
		}
		return
	}
	if !completed || g.passThrough {
		return
	}
	if g.status != 0 || g.buf.Len() > 0 {
		if g.status == 0 {
			g.status = http.StatusOK
		}
		if !g.headerWritten {
			g.headerWritten = true
			g.w.WriteHeader(g.status)
		}
		if g.buf.Len() > 0 {
			_, _ = g.w.Write(g.buf.Bytes())
		}
	}
}

// WithAssetCompression streams gzip-compressed static assets (JS, CSS, HTML,
// SVG, JSON, WASM) for remote and proxied peers that advertise gzip support.
// Direct loopback webview requests skip compression because the shared-memory
// pipe is faster uncompressed and /assets/* uses no-store locally.
func WithAssetCompression(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" ||
			(r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			!isCompressibleAssetPath(r.URL.Path) ||
			isLocalLoopbackAssetRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		appendVaryAcceptEncoding(w.Header())
		if r.Method != http.MethodGet ||
			r.Header.Get("Range") != "" ||
			r.Header.Get("If-Match") != "" ||
			r.Header.Get("If-Unmodified-Since") != "" ||
			!acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{w: w}
		completed := false
		defer func() { gw.finish(completed) }()
		next.ServeHTTP(gw, r)
		completed = true
	})
}

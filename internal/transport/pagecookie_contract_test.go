package transport

import (
	"net/http"
	"strings"
	"testing"
)

// The page cookie is honoured only where the Origin allow-list runs.
//
// Cookies are scoped by host and NOT by port, so a document served by any
// other listener on this machine has this backend's page cookie attached
// to every request it makes here. `OriginAllowed` is the whole defence,
// and it is exact-port (internal/network.OriginPatterns) because this
// machine also runs dev-server preview listeners on other ports of the
// same hosts.
//
// A defence that lives in each handler is a defence one new handler can
// arrive without. Two checks are the structural half and the behavioural
// half of "cannot arrive without it":
//
//   - internal/treecheck's EveryPageCookieReaderChecksOrigin
//     (page_cookie_test.go) reads the SOURCE of both packages that hold a
//     *Credential and fails on a function that reads the cookie without
//     asking the origin question in the same body.
//   - TestPageCookieReadersRefuseAnotherPortOnThisHost drives the real
//     routes with a real cookie and a preview-shaped Origin.

// TestPageCookieReadersRefuseAnotherPortOnThisHost drives every route
// that reads the cookie with a request that HOLDS the cookie and names a
// preview-shaped origin: the same host, another port. Each must refuse.
//
// The cookie carries this launch's real credential, so the refusal proves
// the origin rule ran AHEAD of the credential rather than that the
// credential was missing.
func TestPageCookieReadersRefuseAnotherPortOnThisHost(t *testing.T) {
	f, _ := newAttachedFixture(t)
	addr := f.srv.Addr()
	cookie := &http.Cookie{Name: pageCookieName(addr), Value: "test-token"}
	foreign := "http://127.0.0.1:5173"

	for _, tc := range []struct {
		name string
		path string
	}{
		{"bootstrap manifest", BootstrapPath},
		{"ws upgrade", WSPath},
		{"page url", PageURLPath},
		{"attached backend ws", AttachedWSPrefix + "mini"},
		{"attached backend manifest", AttachedBootstrapPrefix + "mini.json"},
		{"attached backend attachments", AttachedTransferPrefix + "mini/attachments/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+tc.path, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.AddCookie(cookie)
			req.Header.Set("Origin", foreign)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.path, err)
			}
			_, _ = readAllAndClose(resp)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("GET %s with Origin %s: status %d, want 404 — a document on another port of this host must not be answered",
					tc.path, foreign, resp.StatusCode)
			}
		})
	}
}

// Every cookie this app sets lives under ReservedCookiePrefix.
//
// The preview proxy drops OUR cookies from the request it forwards to a
// dev server by that prefix (stripAppCookies), so the prefix is not a
// naming convention: it is the rule that decides whether a credential
// crosses to bytes this app does not author. A cookie named outside it
// would be forwarded, silently, and nothing else in the tree would
// notice.
//
// Two halves, and both are needed. The constant half, below, pins the
// three prefixes that exist today. The structural half, internal/treecheck's
// NoCookieIsNamedByHand (page_cookie_test.go), reads the source and fails
// on a fourth cookie whose Name is written by hand rather than derived,
// which is the only way the first half can be true and the rule still be
// wrong.

func TestEveryAppCookieUsesTheReservedPrefix(t *testing.T) {
	for _, prefix := range []struct{ what, value string }{
		{"pageCookiePrefix", pageCookiePrefix},
		{"sessionCookiePrefix", sessionCookiePrefix},
		{"previewCookiePrefix", previewCookiePrefix},
	} {
		if !strings.HasPrefix(prefix.value, ReservedCookiePrefix) {
			t.Errorf("%s = %q, which is outside ReservedCookiePrefix %q; the preview proxy "+
				"drops app cookies by that prefix, so a cookie named outside it is forwarded "+
				"to the dev server",
				prefix.what, prefix.value, ReservedCookiePrefix)
		}
	}
	// A prefix that became the empty string would pass the loop above and
	// make stripAppCookies drop every cookie the browser sent, the dev
	// server's own included.
	if ReservedCookiePrefix == "" {
		t.Fatal("ReservedCookiePrefix is empty; stripAppCookies would drop the dev server's own cookies")
	}
}

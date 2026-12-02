package forgeapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Request is one forge API call.
type Request struct {
	Method string // empty means GET
	// Path is relative to the host's REST base ("repos/o/r/pulls/1",
	// "projects/g%2Fr/merge_requests"), with an optional query. It is an
	// absolute https URL only when Attachment is set.
	Path  string
	Query url.Values
	// Header carries Range, If-None-Match and Accept. Authorization,
	// Private-Token and Host are refused. A request with a header of its
	// own does not use the ETag store: the client adds no If-None-Match
	// and stores no answer, and a 304 to the caller's own If-None-Match
	// is NotModified with no body.
	Header http.Header
	// Body is JSON-encoded; an io.Reader passes through.
	Body any
	// Timeout bounds the whole call, headers and body; zero takes
	// Options.ReadTimeout. A shorter context deadline wins.
	Timeout time.Duration
	// Attachment allows an absolute Path. Only the attachment fetchers set
	// it.
	Attachment bool
	// MaxBodyBytes bounds the body Do, JSON and Pages read for this
	// request; zero takes Options.MaxBodyBytes. A read whose measured
	// worst-case page is past the default names its own bound, at most
	// maxRequestBodyBytes. Stream takes its limit as an argument and
	// refuses one here.
	MaxBodyBytes int64

	// expiryLookup marks the client's own token expiry lookup: it runs no
	// lookup itself and a 401 is returned as is, without the token refresh.
	expiryLookup bool
}

// Response is a forge answer. Whether the request was interactive comes
// from its context (WithInteractive), not the Request.
type Response struct {
	Status int
	Header http.Header
	// Body is the response body for Do, JSON and GraphQL, bounded by
	// Request.MaxBodyBytes or Options.MaxBodyBytes; nil for Stream.
	Body []byte
	// NotModified is a 304. Do and JSON answer one the store revalidated
	// with the stored body and the headers it came with; a 304 to the
	// caller's own If-None-Match has no body.
	NotModified bool
	// Credential is the fingerprint of the token that was sent for this answer
	// (CredentialFingerprint names the one the next request sends). A call
	// re-reads its credential and retries after a 401, so the two can
	// differ: a caller that caches what the answer says about the login
	// keys the entry on this one.
	Credential string
	// Rate is the quota the response's headers reported, nil when none.
	Rate *RateLimit
}

// Client talks to one forge host. Obtain it from Service.GitHub or
// Service.GitLab. Safe for concurrent use; at most four requests per host
// are in flight.
type Client struct {
	svc   *Service
	forge string
	host  string
	err   error
	slots chan struct{}

	// readMu guards reading, the one token read in flight. Every request
	// that needs the credential meanwhile waits for it (credential.go).
	readMu  sync.Mutex
	reading *credentialRead

	// credMu guards the credential and the resolved bases. A request's
	// header is written under the read lock and the token is zeroed under
	// the write lock, so no request sends a zeroed token.
	credMu    sync.RWMutex
	token     *Token
	fp        string
	readAt    time.Time
	failErr   error
	failUntil time.Time
	rest      *url.URL
	graphQL   *url.URL
	// http is the host's HTTP client (Service.hostClient), resolved with
	// the bases; nil until then.
	http    *http.Client
	baseCfg clientBaseConfig
	// expiryLookup is SourceInfo.ExpiryLookup of the current token.
	expiryLookup bool

	// expiry is what the client learned of the current token's expiry
	// (expiry.go).
	expiry expiryState
}

// httpClient is the host's HTTP client, the Service's shared one until
// the bases are resolved.
func (c *Client) httpClient() *http.Client {
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	if c.http == nil {
		return c.svc.follow
	}
	return c.http
}

// Do sends r and returns the answer read whole. A GET with no header of
// its own whose URL the ETag store holds is sent conditionally; a 304
// returns the stored body with NotModified. Errors follow the table in
// docs/architecture/forge-transport.md#errors.
func (c *Client) Do(ctx context.Context, r Request) (*Response, error) {
	return c.call(ctx, r, false)
}

// JSON is Do decoding a successful body into out.
func (c *Client) JSON(ctx context.Context, r Request, out any) (*Response, error) {
	resp, err := c.call(ctx, r, false)
	if err != nil {
		return resp, err
	}
	if out != nil {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return resp, fmt.Errorf("forge %s %s: decode response: %w", methodOf(r), c.host, err)
		}
	}
	return resp, nil
}

// GraphQL posts doc with vars as the JSON variables (never interpolated
// into the document) and decodes the envelope's data into out. The
// document's operation is sent as operationName so the forge (and the
// isolated boot's fake, which dispatches on it) runs that one. A
// document not made by NewDocument, or made for the other forge, is
// refused before anything is sent. Errors in the envelope are a
// *GraphQLError, returned with the Response and with any data beside
// them decoded into out, so the caller decides what partial data it
// accepts. Both forges serve it; a GitLab request draws on the same
// quota pool as its REST calls (pool).
func (c *Client) GraphQL(ctx context.Context, doc Document, vars map[string]any, out any) (*Response, error) {
	switch {
	case doc.text == "":
		return nil, errors.New("forgeapi: a GraphQL request sends a document NewDocument made")
	case doc.forge != c.forge:
		return nil, fmt.Errorf("forgeapi: a %s GraphQL document sent to %s", doc.forge, c.forge)
	}
	payload := map[string]any{"query": doc.text, "operationName": doc.operation}
	if len(vars) > 0 {
		payload["variables"] = vars
	}
	resp, err := c.call(ctx, Request{Method: http.MethodPost, Body: payload, MaxBodyBytes: doc.maxBody}, true)
	var gqlErr *GraphQLError
	if err != nil && !errors.As(err, &gqlErr) {
		return resp, err
	}
	data := json.RawMessage(nil)
	if gqlErr != nil {
		data = gqlErr.Data
	} else if env, ok := parseGraphQLEnvelope(resp.Body); ok {
		data = env.Data
	} else {
		return resp, fmt.Errorf("forge GraphQL %s: response is not a GraphQL envelope", c.host)
	}
	if out != nil && len(data) > 0 && string(data) != "null" {
		if decodeErr := json.Unmarshal(data, out); decodeErr != nil {
			if gqlErr != nil {
				gqlErr.Undecoded = true
			}
			return resp, errors.Join(err, fmt.Errorf("forge GraphQL %s: decode data: %w", c.host, decodeErr))
		}
	}
	return resp, err
}

// CredentialFingerprint names the login the client's next request sends:
// a digest of the current token, read the way a request reads it (at
// first use, again after five minutes, and after a 401 replaced it). A
// caller keys what it caches about the authenticated identity (the
// viewer, the viewer's permissions) on it, so another login never reads
// the previous one's answers. It fails as a request would without a
// token.
func (c *Client) CredentialFingerprint(ctx context.Context) (string, error) {
	if err := c.usable(); err != nil {
		return "", err
	}
	if err := c.credential(ctx); err != nil {
		return "", err
	}
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.fp, nil
}

// Pages sends r and follows the next page, GitLab's X-Next-Page first,
// then a Link rel="next" (GitHub's, and GitLab's keyset pagination), for
// as long as visit answers more. The page cap is visit's: it returns
// false once the caller has the pages it wants. A next link off the
// host's REST base is refused. GitLab builds its Link from the
// instance's configured host and port and the scheme Rails saw, which
// can differ from the base glab names, so its page number is followed
// on the client's own base.
func (c *Client) Pages(ctx context.Context, r Request, visit func(*Response) (more bool, err error)) error {
	next := r
	for {
		resp, err := c.Do(ctx, next)
		if err != nil {
			return err
		}
		more, err := visit(resp)
		if err != nil || !more {
			return err
		}
		following, ok, err := c.nextPage(resp, next)
		if err != nil || !ok {
			return err
		}
		next = following
	}
}

func (c *Client) nextPage(resp *Response, r Request) (Request, bool, error) {
	if page := strings.TrimSpace(resp.Header.Get("X-Next-Page")); page != "" {
		query := url.Values{}
		for k, v := range r.Query {
			query[k] = v
		}
		query.Set("page", page)
		r.Query = query
		return r, true, nil
	}
	if link := nextLink(resp.Header.Values("Link")); link != "" {
		target, err := url.Parse(link)
		if err != nil {
			return Request{}, false, fmt.Errorf("forge %s: next page link: %w", c.host, err)
		}
		c.credMu.RLock()
		base := c.rest
		c.credMu.RUnlock()
		prefix := base.String()
		if !strings.HasPrefix(target.String(), prefix) {
			return Request{}, false, fmt.Errorf("forge %s: next page link %s is off the API base", c.host, RedactURL(target))
		}
		r.Path = strings.TrimPrefix(target.String(), prefix)
		r.Query = nil
		return r, true, nil
	}
	return Request{}, false, nil
}

// nextLink finds rel="next" in RFC 8288 Link header values.
func nextLink(values []string) string {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
			if !ok {
				continue
			}
			for _, param := range strings.Split(params, ";") {
				name, val, _ := strings.Cut(strings.TrimSpace(param), "=")
				if strings.EqualFold(name, "rel") && strings.Trim(val, `"`) == "next" {
					return strings.Trim(strings.TrimSpace(target), "<>")
				}
			}
		}
	}
	return ""
}

// exchange is one prepared request: the http.Request, the gate lease and
// the ETag key it may revalidate.
type exchange struct {
	req     *http.Request
	key     gateKey
	lease   lease
	graphQL bool
	etag    *etagEntry
	// etagKey is the request's ETag store key, zero for a request that
	// does not use the store (prepare).
	etagKey etagKey
	body    bool // carries a body that cannot be resent
	// noRefresh returns a 401 as is (Request.expiryLookup).
	noRefresh bool
	// sent is written by authTransport with the fingerprint of the token
	// it put on the wire, which is the client's CURRENT token at send time:
	// a request prepared before a refresh and sent after it carries the
	// new one, while key.fingerprint still names the old.
	sent *sentCredential
}

// sentCredential is the exchange's slot for the credential that went out,
// reached from the request's context by authTransport.
type sentCredential struct {
	mu sync.Mutex
	fp string
}

type sentCredentialCtx struct{}

// credential is the fingerprint of the token this exchange sent, or the
// one it was prepared with when nothing went out (an unauthorized host).
func (ex *exchange) credential() string {
	if ex.sent != nil {
		ex.sent.mu.Lock()
		defer ex.sent.mu.Unlock()
		if ex.sent.fp != "" {
			return ex.sent.fp
		}
	}
	return ex.key.fingerprint
}

// bodyLimit is the bound on r's body: its own MaxBodyBytes, else the
// Service's. A bound below zero or past maxRequestBodyBytes is refused.
func (c *Client) bodyLimit(r Request) (int64, error) {
	switch {
	case r.MaxBodyBytes == 0:
		return c.svc.opts.MaxBodyBytes, nil
	case r.MaxBodyBytes < 0 || r.MaxBodyBytes > maxRequestBodyBytes:
		return 0, fmt.Errorf("forgeapi: Request.MaxBodyBytes %d is outside 1 to %d", r.MaxBodyBytes, int64(maxRequestBodyBytes))
	}
	return r.MaxBodyBytes, nil
}

func (c *Client) call(ctx context.Context, r Request, graphQL bool) (*Response, error) {
	limit, err := c.bodyLimit(r)
	if err != nil {
		return nil, notSent(err)
	}
	ctx, cancel := c.withTimeout(ctx, r.Timeout)
	defer cancel()
	refreshed := false
	for {
		resp, retry, err := c.attempt(ctx, r, graphQL, limit, refreshed)
		if !retry {
			return resp, c.settleProbe(ctx, err)
		}
		refreshed = true
	}
}

func (c *Client) attempt(ctx context.Context, r Request, graphQL bool, limit int64, refreshed bool) (*Response, bool, error) {
	ex, err := c.prepare(ctx, r, graphQL)
	if err != nil {
		return nil, false, notSent(err)
	}
	if ex.etagKey.url != "" {
		if entry, ok := c.svc.etags.lookup(ex.etagKey); ok {
			ex.etag = entry
			ex.req.Header.Set("If-None-Match", entry.etag)
		}
	}
	release, err := c.acquire(ctx)
	if err != nil {
		return nil, false, notSent(err)
	}
	defer release()
	resp, err := c.send(ctx, c.httpClient(), ex.req)
	if err != nil {
		return nil, false, err
	}
	defer drain(resp)
	body, readErr := readBounded(resp.Body, limit)
	if readErr != nil {
		// A write's 4xx is the forge refusing it whatever its body says, so
		// a body cut short is settled by its status with what arrived.
		refused := mutation(ex.req.Method) && resp.StatusCode >= 400 && resp.StatusCode <= 499
		if !errors.Is(readErr, ErrBodyTooLarge) && !refused {
			return nil, false, c.bodyError(ctx, ex.req, readErr)
		}
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			return nil, false, fmt.Errorf("forge %s %s: %w (limit %d)", ex.req.Method, c.redact(ex.req.URL), ErrBodyTooLarge, limit)
		}
	}
	return c.settle(ctx, ex, ex.req, resp, body, limit, refreshed)
}

// settle classifies a read answer, updates the gate and the ETag store and
// decides whether the call retries after a token refresh, or, for a
// mutation's second 401, probes the login (probeNeeded). limit bounds a
// stored body a 304 answers with, as it bounds one read off the wire: the
// request that stored it may have had a larger bound.
func (c *Client) settle(ctx context.Context, ex *exchange, answered *http.Request, resp *http.Response, body []byte, limit int64, refreshed bool) (*Response, bool, error) {
	now := c.svc.now()
	rate := c.observe(ex, resp.Header)
	c.observeExpiry(ex.key.fingerprint, resp.Header)
	result := classify(answer{
		host: c.host, pool: ex.key.pool, method: ex.req.Method, url: c.redact(answered.URL),
		status: resp.StatusCode, header: resp.Header, body: body, graphQL: ex.graphQL, now: now,
	})
	out := &Response{Status: resp.StatusCode, Header: resp.Header, Body: body, Rate: rate, Credential: ex.credential()}
	switch result.outcome {
	case outcomeRateLimited:
		limited := result.err.(*RateLimitedError)
		limited.Until = c.svc.gates.limited(ex.lease, limited.Until, now)
		return nil, false, limited
	case outcomeUnauthorized:
		used := ex.credential()
		if ex.noRefresh {
			return nil, false, result.err
		}
		if refreshed {
			if mutation(ex.req.Method) {
				// The probe runs once this attempt has released its slot.
				return nil, false, &probeNeeded{unauthorized: result.err, fingerprint: used}
			}
			return nil, false, c.unauthenticated(result.err, used)
		}
		if err := c.refresh(ctx, used); err != nil {
			if mutation(ex.req.Method) {
				return nil, false, &RefusalError{Refusal: result.err, Step: RefusalStepCredential, Err: err}
			}
			return nil, false, err
		}
		if ex.body {
			// The body is spent; the next call uses the new token.
			return nil, false, &TransientError{Err: result.err}
		}
		return nil, true, nil
	case outcomeNotModified:
		c.svc.gates.succeeded(ex.lease, now)
		out.NotModified = true
		out.Body = nil
		if ex.etag != nil && int64(len(ex.etag.body)) > limit {
			return nil, false, fmt.Errorf("forge %s %s: %w (limit %d)", ex.req.Method, c.redact(answered.URL), ErrBodyTooLarge, limit)
		}
		if ex.etag != nil {
			out.Body = append([]byte(nil), ex.etag.body...)
			out.Header = ex.etag.header.Clone()
		}
		return out, false, nil
	case outcomeOK, outcomeGraphQL:
		c.svc.gates.succeeded(ex.lease, now)
		if ex.etagKey.url != "" {
			if tag := resp.Header.Get("ETag"); tag != "" && resp.StatusCode == http.StatusOK {
				c.svc.etags.store(ex.etagKey, tag, body, resp.Header)
			} else if ex.etag != nil {
				c.svc.etags.remove(ex.etagKey)
			}
		}
		return out, false, result.err
	case outcomeNotFound, outcomeStatus:
		return nil, false, result.err
	}
	panic(fmt.Sprintf("forgeapi: response outcome %d", result.outcome))
}

// observe records the response's quota and returns it.
func (c *Client) observe(ex *exchange, header http.Header) *RateLimit {
	rate := parseRateLimit(header, ex.key.pool)
	if rate != nil {
		key := ex.key
		key.pool = rate.Pool
		c.svc.gates.observe(key, rate)
	}
	return rate
}

func (c *Client) usable() error {
	switch {
	case c.err != nil:
		return c.err
	case c.svc.isClosed():
		return errClosed
	}
	return nil
}

// pool is the quota pool a request draws on, known before the forge names
// it: GitHub keeps GraphQL apart from REST, GitLab has one pool for
// authenticated API calls.
func (c *Client) pool(graphQL bool) string {
	switch {
	case c.forge == ForgeGitLab:
		return "throttle_authenticated_api"
	case graphQL:
		return "graphql"
	}
	return "core"
}

func (c *Client) withTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = c.svc.opts.ReadTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (c *Client) acquire(ctx context.Context) (func(), error) {
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, nil
	case <-ctx.Done():
		return nil, c.contextError(ctx, nil)
	}
}

// send runs one request and maps a failure to reach the forge to a
// *TransientError whose message carries the redacted URL, or the caller's
// cancellation; one before a connection existed is also a NotSentError.
func (c *Client) send(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err == nil {
		return resp, nil
	}
	cause := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cause = urlErr.Err
	}
	var failed error = &TransientError{Err: fmt.Errorf("%s %s: %w", req.Method, c.redact(req.URL), cause)}
	if errors.Is(ctx.Err(), context.Canceled) {
		failed = fmt.Errorf("forge %s %s: %w", req.Method, c.redact(req.URL), context.Canceled)
	}
	if neverConnected(cause) {
		failed = notSent(failed)
	}
	return nil, failed
}

func (c *Client) bodyError(ctx context.Context, req *http.Request, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("forge %s %s: %w", req.Method, c.redact(req.URL), context.Canceled)
	}
	return &TransientError{Err: fmt.Errorf("%s %s: read body: %w", req.Method, c.redact(req.URL), err)}
}

// contextError reports a call that ended waiting: cancelled by its caller,
// or out of time, which is transient.
func (c *Client) contextError(ctx context.Context, cause error) error {
	if cause == nil {
		cause = ctx.Err()
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &TransientError{Err: fmt.Errorf("forge %s: %w", c.host, cause)}
	}
	return fmt.Errorf("forge %s: %w", c.host, cause)
}

// readBounded reads at most limit bytes; a longer body returns what was
// read with ErrBodyTooLarge, and a failed read what arrived before it.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return body, err
	}
	if int64(len(body)) > limit {
		return body[:limit], ErrBodyTooLarge
	}
	return body, nil
}

// drain closes a response after discarding a bounded remainder, so the
// connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// probeNeeded is settle's answer to a mutation's 401 after the refresh
// left the token as it was: GitLab answers a merge the user may not
// perform with 401, the same status an expired token gets. The calling
// loop settles it with settleProbe after the attempt released its host
// slot, since the probe needs a slot of its own: probing inside the
// attempt let mutations holding every slot wait on probes that could
// never start.
type probeNeeded struct {
	unauthorized error // the mutation's 401 *StatusError
	fingerprint  string
}

func (p *probeNeeded) Error() string { return p.unauthorized.Error() }

func mutation(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead:
		return false
	}
	return true
}

// settleProbe turns a probeNeeded into the call's error with one GET of
// the login's own user (the same path on both forges); any other err is
// returned as is. A probe answered 200 means the token is live, so the
// 401 is the forge refusing the action and reaches the caller as its
// *StatusError. A probe answered 401 is a dead login. A probe that failed
// any other way (rate limited, a 5xx, unreachable, out of time,
// cancelled) leaves the login's state unknown: the call's error is a
// *RefusalError carrying the mutation's 401 and the probe's error, which
// the caller retries.
func (c *Client) settleProbe(ctx context.Context, err error) error {
	probe, ok := err.(*probeNeeded)
	if !ok {
		return err
	}
	_, probeErr := c.Do(ctx, Request{Path: "user", Timeout: expiryLookupTimeout, expiryLookup: true})
	if probeErr == nil {
		return probe.unauthorized
	}
	if status, ok := errors.AsType[*StatusError](probeErr); ok && status.Status == http.StatusUnauthorized {
		return c.unauthenticated(probe.unauthorized, probe.fingerprint)
	}
	return &RefusalError{Refusal: probe.unauthorized, Step: RefusalStepProbe, Err: probeErr}
}

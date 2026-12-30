//go:build !noremote

package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agent-overflow/internal/diagenv"
)

const (
	relaySendTimeout      = 10 * time.Second
	relayMaxResponseBytes = 4096
)

// DefaultRelayURL is the hosted push relay URL compiled into official builds.
// Override at build time via -ldflags "-X agent-overflow/internal/push.DefaultRelayURL=..."
// or per host via AO_PUSH_RELAY_URL. Never accept a relay URL from a phone.
var DefaultRelayURL = "https://ao-push-relay-133095181688.us-central1.run.app"

// ResolveRelayURL returns the configured relay base URL from the host
// environment override (AO_PUSH_RELAY_URL) or DefaultRelayURL. Never accept a
// relay URL from a remote client.
func ResolveRelayURL() string {
	if env := strings.TrimSpace(diagenv.Value(diagenv.PushRelayURL)); env != "" {
		return strings.TrimRight(env, "/")
	}
	return strings.TrimRight(strings.TrimSpace(DefaultRelayURL), "/")
}

// IsCustomRelayURL reports whether raw overrides the default hosted relay URL.
func IsCustomRelayURL(raw string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	def := strings.TrimRight(strings.TrimSpace(DefaultRelayURL), "/")
	return trimmed != "" && trimmed != def
}

// RelaySender posts opaque encrypted envelopes to the AO push relay.
type RelaySender struct {
	baseURL string
	host    string
	client  *http.Client
}

// NewRelaySender constructs a RelaySender for baseURL. Non-loopback endpoints
// must use https.
func NewRelaySender(baseURL string) (*RelaySender, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("push: relay url is empty")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("push: invalid relay url %q", baseURL)
	}
	host := parsed.Hostname()
	isLoopback := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !isLoopback) {
		return nil, fmt.Errorf("push: relay url must use https: %q", baseURL)
	}
	return &RelaySender{
		baseURL: baseURL,
		host:    parsed.Host,
		client:  &http.Client{Timeout: relaySendTimeout},
	}, nil
}

// Host returns the relay's host:port for status display.
func (s *RelaySender) Host() string {
	if s == nil {
		return ""
	}
	return s.host
}

type relaySendRequest struct {
	GrantID    string `json:"grantId"`
	Priority   string `json:"priority"`
	TTLSeconds int    `json:"ttlSeconds"`
	Payload    string `json:"payload"`
}

func (s *RelaySender) Send(ctx context.Context, message Message) error {
	body, err := json.Marshal(relaySendRequest{
		GrantID:    message.GrantID,
		Priority:   message.Priority,
		TTLSeconds: message.TTLSeconds,
		Payload:    message.Payload,
	})
	if err != nil {
		return fmt.Errorf("push: encode relay request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v1/send", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("push: build relay request: %w", err)
	}
	// Send via X-AO-Authorization so Cloud Run's Google Frontend does not
	// intercept Authorization: Bearer as a Google IAM OIDC JWT.
	req.Header.Set("X-AO-Authorization", "Bearer "+message.SendSecret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("push: send to relay: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(io.LimitReader(resp.Body, relayMaxResponseBytes))

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		return nil
	case http.StatusGone:
		return ErrGrantGone
	case http.StatusConflict:
		return ErrAddressSuspended
	default:
		return fmt.Errorf("push: relay rejected send with HTTP %d", resp.StatusCode)
	}
}

// RelinquishGrant deletes this host's own grant at the relay. Best-effort; a
// 404/204 is treated as success.
func (s *RelaySender) RelinquishGrant(ctx context.Context, grantID, sendSecret string) error {
	if strings.TrimSpace(grantID) == "" || strings.TrimSpace(sendSecret) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodDelete,
		s.baseURL+"/v1/grants/"+url.PathEscape(grantID),
		nil,
	)
	if err != nil {
		return fmt.Errorf("push: build relay relinquish request: %w", err)
	}
	req.Header.Set("X-AO-Authorization", "Bearer "+sendSecret)
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("push: relinquish grant at relay: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(io.LimitReader(resp.Body, relayMaxResponseBytes))
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("push: relay relinquish returned HTTP %d", resp.StatusCode)
}

var (
	_ Sender       = (*RelaySender)(nil)
	_ Relinquisher = (*RelaySender)(nil)
)

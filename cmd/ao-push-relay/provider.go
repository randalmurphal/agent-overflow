package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"golang.org/x/oauth2"
)

// ErrAddressGone reports that the upstream push provider definitively rejected
// the installation's address (e.g. FCM UNREGISTERED or APNs 410 Unregistered).
var ErrAddressGone = errors.New("relay provider: push address unregistered")

// ErrUnsupportedPlatform reports an installation platform that this relay
// instance has no provider configured for.
var ErrUnsupportedPlatform = errors.New("relay provider: unsupported platform")

// DeliveryRequest is one opaque encrypted message handed to a platform push
// provider. The relay never inspects or decrypts Payload.
type DeliveryRequest struct {
	Platform   string
	Address    string
	GrantID    string
	Priority   string // "high" or "normal"
	TTLSeconds int
	Payload    string // base64url AES-256-GCM ciphertext
	CollapseID string // optional opaque collapse identifier (used on APNs)
}

// Provider delivers verification challenges and opaque encrypted push envelopes
// to upstream platform services (FCM for Android, direct APNs for iOS).
type Provider interface {
	SendVerification(ctx context.Context, platform, address, requestID, nonce string) error
	SendPayload(ctx context.Context, req DeliveryRequest) error
}

// RouterProvider dispatches by platform ("android" -> FCM, "ios" -> APNs).
type RouterProvider struct {
	Android Provider
	IOS     Provider
}

func (r *RouterProvider) forPlatform(platform string) (Provider, error) {
	switch platform {
	case "android":
		if r.Android == nil {
			return nil, ErrUnsupportedPlatform
		}
		return r.Android, nil
	case "ios":
		if r.IOS == nil {
			return nil, ErrUnsupportedPlatform
		}
		return r.IOS, nil
	default:
		return nil, ErrUnsupportedPlatform
	}
}

func (r *RouterProvider) SendVerification(ctx context.Context, platform, address, requestID, nonce string) error {
	p, err := r.forPlatform(platform)
	if err != nil {
		return err
	}
	return p.SendVerification(ctx, platform, address, requestID, nonce)
}

func (r *RouterProvider) SendPayload(ctx context.Context, req DeliveryRequest) error {
	p, err := r.forPlatform(req.Platform)
	if err != nil {
		return err
	}
	return p.SendPayload(ctx, req)
}

// FCMProvider sends data-only messages through Firebase Cloud Messaging HTTP
// v1 using Cloud Run's attached GCP service account (ADC, zero static JSON
// key files). Uses Firebase Installation IDs (`message.fid`) by default,
// matching firebase-messaging 25.1.3+ FID registration.
type FCMProvider struct {
	endpoint string
	tokens   oauth2.TokenSource
	client   *http.Client
	useFID   bool
}

func NewFCMProvider(projectID string, tokens oauth2.TokenSource) *FCMProvider {
	endpoint := "https://fcm.googleapis.com/v1/projects/" + url.PathEscape(projectID) + "/messages:send"
	return &FCMProvider{
		endpoint: endpoint,
		tokens:   tokens,
		client:   &http.Client{Timeout: 10 * time.Second},
		useFID:   true,
	}
}

type fcmEnvelope struct {
	Message fcmMessage `json:"message"`
}

type fcmMessage struct {
	FID     string            `json:"fid,omitempty"`
	Token   string            `json:"token,omitempty"`
	Data    map[string]string `json:"data"`
	Android fcmAndroidConfig  `json:"android"`
}

type fcmAndroidConfig struct {
	Priority string `json:"priority"`
	TTL      string `json:"ttl"`
}

func (f *FCMProvider) SendVerification(ctx context.Context, _, address, requestID, nonce string) error {
	msg := fcmMessage{
		Data: map[string]string{
			"v":    "1",
			"type": "verify",
			"rid":  requestID,
			"n":    nonce,
		},
		Android: fcmAndroidConfig{
			Priority: "high",
			TTL:      "120s",
		},
	}
	f.setTarget(&msg, address)
	return f.send(ctx, msg)
}

func (f *FCMProvider) SendPayload(ctx context.Context, req DeliveryRequest) error {
	priority := "high"
	if req.Priority == "normal" {
		priority = "normal"
	}
	ttl := req.TTLSeconds
	if ttl <= 0 {
		ttl = 3600
	}
	msg := fcmMessage{
		Data: map[string]string{
			"v":   "1",
			"gid": req.GrantID,
			"ct":  req.Payload,
		},
		Android: fcmAndroidConfig{
			Priority: priority,
			TTL:      strconv.Itoa(ttl) + "s",
		},
	}
	f.setTarget(&msg, req.Address)
	return f.send(ctx, msg)
}

func (f *FCMProvider) setTarget(msg *fcmMessage, address string) {
	if f.useFID {
		msg.FID = address
	} else {
		msg.Token = address
	}
}

func (f *FCMProvider) send(ctx context.Context, msg fcmMessage) error {
	tok, err := f.tokens.Token()
	if err != nil {
		return fmt.Errorf("fcm token: %w", err)
	}
	body, err := json.Marshal(fcmEnvelope{Message: msg})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("fcm send: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return fmt.Errorf("fcm read response: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if isFCMAddressGone(resp.StatusCode, respBody) {
		return ErrAddressGone
	}
	return fmt.Errorf("fcm rejected request with HTTP %d", resp.StatusCode)
}

type fcmErrorEnvelope struct {
	Error struct {
		Status  string `json:"status"`
		Details []struct {
			Type      string `json:"@type"`
			ErrorCode string `json:"errorCode"`
		} `json:"details"`
	} `json:"error"`
}

func isFCMAddressGone(status int, body []byte) bool {
	if status != http.StatusNotFound && status != http.StatusBadRequest {
		return false
	}
	var parsed fcmErrorEnvelope
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	for _, d := range parsed.Error.Details {
		if d.ErrorCode == "UNREGISTERED" {
			return true
		}
	}
	return false
}

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	maxRequestBytes    = 16 * 1024
	maxPayloadBytes    = 3600 // base64url ciphertext cap, safely under 4 KiB FCM/APNs limits
	maxAddressBytes    = 512
	maxIDBytes         = 128
	challengeTTL       = 2 * time.Minute
	installationTTL    = 180 * 24 * time.Hour
	grantTTL           = 90 * 24 * time.Hour
	minSendTTLSeconds  = 1
	maxSendTTLSeconds  = 86400
	challengeGlobalKey = "global"
)

// Server serves the AO push relay HTTP API. It never logs provider addresses,
// bearer secrets, nonces, or encrypted payload bodies.
type Server struct {
	store    Store
	provider Provider
	now      func() time.Time
	logf     func(string, ...any)

	challengeIPLimit      *windowLimiter
	challengeAddressLimit *windowLimiter
	challengeGlobalLimit  *windowLimiter
	sendGrantLimit        *windowLimiter
	sendInstallLimit      *windowLimiter
}

func NewServer(store Store, provider Provider) *Server {
	return &Server{
		store:                 store,
		provider:              provider,
		now:                   time.Now,
		logf:                  log.Printf,
		challengeIPLimit:      newWindowLimiter(time.Minute, 10, 4096),
		challengeAddressLimit: newWindowLimiter(time.Minute, 3, 4096),
		challengeGlobalLimit:  newWindowLimiter(time.Minute, 200, 4),
		sendGrantLimit:        newWindowLimiter(time.Minute, 60, 16384),
		sendInstallLimit:      newWindowLimiter(time.Minute, 120, 8192),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /v1/installations/challenge", s.handleChallenge)
	mux.HandleFunc("POST /v1/installations/confirm", s.handleConfirm)
	mux.HandleFunc("POST /v1/grants", s.handleCreateGrant)
	mux.HandleFunc("DELETE /v1/grants/{grantId}", s.handleDeleteGrant)
	mux.HandleFunc("POST /v1/send", s.handleSend)
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type challengeReq struct {
	InstallationID string `json:"installationId,omitempty"`
	Platform       string `json:"platform"`
	Address        string `json:"address"`
	RequestID      string `json:"requestId"`
}

type challengeResp struct {
	InstallationID string `json:"installationId"`
	MgmtSecret     string `json:"mgmtSecret,omitempty"`
	ExpiresAt      int64  `json:"expiresAt"`
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	now := s.now().UTC()
	ip := clientIP(r)
	if !s.challengeGlobalLimit.Allow(challengeGlobalKey, now) || !s.challengeIPLimit.Allow(ip, now) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	var req challengeReq
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.InstallationID = strings.TrimSpace(req.InstallationID)
	req.Platform = strings.TrimSpace(req.Platform)
	req.Address = strings.TrimSpace(req.Address)
	req.RequestID = strings.TrimSpace(req.RequestID)

	if (req.Platform != "android" && req.Platform != "ios") ||
		req.Address == "" || len(req.Address) > maxAddressBytes ||
		req.RequestID == "" || len(req.RequestID) > maxIDBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	addrDigest := sha256Hex(req.Platform + ":" + req.Address)
	if !s.challengeAddressLimit.Allow(addrDigest, now) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}

	var (
		inst       Installation
		mgmtSecret string
	)
	if req.InstallationID != "" {
		bearer := bearerToken(r)
		if bearer == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		existing, err := s.store.GetInstallation(r.Context(), req.InstallationID)
		if errors.Is(err, errNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if err != nil {
			s.logf("relay: challenge read failed: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
			return
		}
		if !secretMatchesHash(bearer, existing.MgmtSecretHash) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		inst = existing
	} else {
		id, err := randomToken(18)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		secret, err := randomToken(32)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		mgmtSecret = secret
		inst = Installation{
			ID:             id,
			MgmtSecretHash: sha256Hex(secret),
		}
	}

	nonce, err := randomToken(24)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	expiresAt := now.Add(challengeTTL)
	inst.Pending = &PendingChallenge{
		RequestID: req.RequestID,
		NonceHash: sha256Hex(nonce),
		Platform:  req.Platform,
		Address:   req.Address,
		ExpiresAt: expiresAt,
	}
	inst.UpdatedAt = now
	if inst.ExpiresAt.Before(now.Add(24 * time.Hour)) {
		inst.ExpiresAt = now.Add(installationTTL)
	}
	if err := s.store.PutInstallation(r.Context(), inst); err != nil {
		s.logf("relay: challenge store failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	if err := s.provider.SendVerification(r.Context(), req.Platform, req.Address, req.RequestID, nonce); err != nil {
		if errors.Is(err, ErrUnsupportedPlatform) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_platform"})
			return
		}
		if errors.Is(err, ErrAddressGone) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "address_invalid"})
			return
		}
		s.logf("relay: challenge send failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "provider_unavailable"})
		return
	}
	writeJSON(w, http.StatusAccepted, challengeResp{
		InstallationID: inst.ID,
		MgmtSecret:     mgmtSecret,
		ExpiresAt:      expiresAt.UnixMilli(),
	})
}

type confirmReq struct {
	InstallationID string `json:"installationId"`
	RequestID      string `json:"requestId"`
	Nonce          string `json:"nonce"`
}

type confirmResp struct {
	InstallationID string `json:"installationId"`
	AddressGen     int64  `json:"addressGen"`
}

func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	bearer := bearerToken(r)
	if bearer == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req confirmReq
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.InstallationID = strings.TrimSpace(req.InstallationID)
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.Nonce = strings.TrimSpace(req.Nonce)
	if req.InstallationID == "" || req.RequestID == "" || req.Nonce == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	inst, err := s.store.GetInstallation(r.Context(), req.InstallationID)
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	if err != nil {
		s.logf("relay: confirm read failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	if !secretMatchesHash(bearer, inst.MgmtSecretHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	confirmed, err := s.store.ConfirmChallenge(r.Context(), req.InstallationID, req.RequestID, sha256Hex(req.Nonce), s.now().UTC())
	if errors.Is(err, errConflict) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "challenge_mismatch"})
		return
	}
	if err != nil {
		s.logf("relay: confirm store failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, confirmResp{
		InstallationID: confirmed.ID,
		AddressGen:     confirmed.AddressGen,
	})
}

type createGrantReq struct {
	InstallationID string `json:"installationId"`
}

type createGrantResp struct {
	GrantID    string `json:"grantId"`
	SendSecret string `json:"sendSecret"`
	ExpiresAt  int64  `json:"expiresAt"`
}

func (s *Server) handleCreateGrant(w http.ResponseWriter, r *http.Request) {
	bearer := bearerToken(r)
	if bearer == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req createGrantReq
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.InstallationID = strings.TrimSpace(req.InstallationID)
	if req.InstallationID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	inst, err := s.store.GetInstallation(r.Context(), req.InstallationID)
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	if err != nil {
		s.logf("relay: create grant read failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	if !secretMatchesHash(bearer, inst.MgmtSecretHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if inst.AddressGen == 0 || inst.Address == "" || inst.AddressDead {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "address_unconfirmed"})
		return
	}
	grantID, err := randomToken(18)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	sendSecret, err := randomToken(32)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	now := s.now().UTC()
	grant := Grant{
		ID:             grantID,
		InstallationID: inst.ID,
		SendSecretHash: sha256Hex(sendSecret),
		CreatedAt:      now,
		LastUsedAt:     now,
		ExpiresAt:      now.Add(grantTTL),
	}
	if err := s.store.CreateGrant(r.Context(), grant, maxGrantsPerInstallation); err != nil {
		if errors.Is(err, errTooManyGrants) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_grants"})
			return
		}
		s.logf("relay: create grant store failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	writeJSON(w, http.StatusCreated, createGrantResp{
		GrantID:    grant.ID,
		SendSecret: sendSecret,
		ExpiresAt:  grant.ExpiresAt.UnixMilli(),
	})
}

func (s *Server) handleDeleteGrant(w http.ResponseWriter, r *http.Request) {
	bearer := bearerToken(r)
	if bearer == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	grantID := strings.TrimSpace(r.PathValue("grantId"))
	if grantID == "" || len(grantID) > maxIDBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	grant, err := s.store.GetGrant(r.Context(), grantID)
	if errors.Is(err, errNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		s.logf("relay: delete grant read failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	// Either the host (holding sendSecret) or the phone (holding mgmtSecret
	// for the owning installation) may revoke the grant.
	authorized := secretMatchesHash(bearer, grant.SendSecretHash)
	if !authorized {
		inst, err := s.store.GetInstallation(r.Context(), grant.InstallationID)
		if err == nil && secretMatchesHash(bearer, inst.MgmtSecretHash) {
			authorized = true
		}
	}
	if !authorized {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if err := s.store.DeleteGrant(r.Context(), grantID); err != nil {
		s.logf("relay: delete grant failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type sendReq struct {
	GrantID    string `json:"grantId"`
	Priority   string `json:"priority"`
	TTLSeconds int    `json:"ttlSeconds"`
	Payload    string `json:"payload"`
	CollapseID string `json:"collapseId,omitempty"`
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	bearer := bearerToken(r)
	if bearer == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req sendReq
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.GrantID = strings.TrimSpace(req.GrantID)
	req.Priority = strings.TrimSpace(req.Priority)
	if req.GrantID == "" || len(req.GrantID) > maxIDBytes ||
		(req.Priority != "high" && req.Priority != "normal") ||
		req.TTLSeconds < minSendTTLSeconds || req.TTLSeconds > maxSendTTLSeconds ||
		req.Payload == "" || len(req.Payload) > maxPayloadBytes ||
		len(req.CollapseID) > 64 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}

	now := s.now().UTC()
	if !s.sendGrantLimit.Allow(req.GrantID, now) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"status": "retry", "error": "rate_limited"})
		return
	}

	grant, err := s.store.GetGrant(r.Context(), req.GrantID)
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusGone, map[string]string{"status": "grant_gone"})
		return
	}
	if err != nil {
		s.logf("relay: send read grant failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "retry"})
		return
	}
	if !secretMatchesHash(bearer, grant.SendSecretHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if now.After(grant.ExpiresAt) {
		_ = s.store.DeleteGrant(r.Context(), grant.ID)
		writeJSON(w, http.StatusGone, map[string]string{"status": "grant_gone"})
		return
	}
	if !s.sendInstallLimit.Allow(grant.InstallationID, now) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"status": "retry", "error": "rate_limited"})
		return
	}

	inst, err := s.store.GetInstallation(r.Context(), grant.InstallationID)
	if errors.Is(err, errNotFound) {
		writeJSON(w, http.StatusGone, map[string]string{"status": "grant_gone"})
		return
	}
	if err != nil {
		s.logf("relay: send read installation failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "retry"})
		return
	}
	if inst.AddressDead || inst.AddressGen == 0 || inst.Address == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"status": "address_suspended"})
		return
	}

	err = s.provider.SendPayload(r.Context(), DeliveryRequest{
		Platform:   inst.Platform,
		Address:    inst.Address,
		GrantID:    grant.ID,
		Priority:   req.Priority,
		TTLSeconds: req.TTLSeconds,
		Payload:    req.Payload,
		CollapseID: req.CollapseID,
	})
	if errors.Is(err, ErrAddressGone) {
		if markErr := s.store.MarkAddressDead(r.Context(), inst.ID, inst.AddressGen, now); markErr != nil {
			s.logf("relay: mark address dead failed: %v", markErr)
		}
		writeJSON(w, http.StatusConflict, map[string]string{"status": "address_suspended"})
		return
	}
	if err != nil {
		s.logf("relay: provider send failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "retry"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil || len(body) > maxRequestBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func bearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(auth[len(prefix):])
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func secretMatchesHash(secret, expectedHex string) bool {
	if secret == "" || expectedHex == "" {
		return false
	}
	got := sha256Hex(secret)
	return subtle.ConstantTimeCompare([]byte(got), []byte(expectedHex)) == 1
}

func randomToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func clientIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		if first, _, ok := strings.Cut(fwd, ","); ok {
			return strings.TrimSpace(first)
		}
		return strings.TrimSpace(fwd)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

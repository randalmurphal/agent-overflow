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
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

var (
	errNotFound      = errors.New("relay store: not found")
	errTooManyGrants = errors.New("relay store: too many active grants for installation")
	errConflict      = errors.New("relay store: conflict")
)

const maxGrantsPerInstallation = 32

// PendingChallenge is an unconfirmed address bind or rotation awaiting
// proof that the phone received the silent verification push.
type PendingChallenge struct {
	RequestID string
	NonceHash string
	Platform  string
	Address   string
	ExpiresAt time.Time
}

// Installation represents one physical phone app installation.
type Installation struct {
	ID             string
	MgmtSecretHash string
	Platform       string
	Address        string
	AddressGen     int64
	AddressDead    bool
	Pending        *PendingChallenge
	UpdatedAt      time.Time
	ExpiresAt      time.Time
}

// Grant is a revocable, send-only capability issued by one installation to
// one paired Agent Overflow host.
type Grant struct {
	ID             string
	InstallationID string
	SendSecretHash string
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// Store persists relay installations and grants. Production uses
// FirestoreStore; unit tests cover both MemoryStore and FirestoreStore.
type Store interface {
	GetInstallation(ctx context.Context, id string) (Installation, error)
	// CreateUnconfirmedInstallation inserts a brand-new unconfirmed
	// installation document (fails with errConflict if it already exists).
	CreateUnconfirmedInstallation(ctx context.Context, inst Installation) error
	// BeginChallenge updates ONLY `pending` and `updatedAt` under a CAS
	// precondition so it can never overwrite a concurrent ConfirmChallenge or
	// MarkAddressDead.
	BeginChallenge(ctx context.Context, id string, pending PendingChallenge, now time.Time) error
	// ConfirmChallenge atomically verifies pending challenge match and promotes
	// the verified platform/address while incrementing AddressGen and extending
	// ExpiresAt to installationTTL.
	ConfirmChallenge(ctx context.Context, id, requestID, nonceHash string, now time.Time) (Installation, error)
	// MarkAddressDead marks AddressDead=true ONLY when current AddressGen
	// matches attemptedGen, so a late UNREGISTERED for an older address never
	// invalidates a newly rotated address.
	MarkAddressDead(ctx context.Context, id string, attemptedGen int64, now time.Time) error

	GetGrant(ctx context.Context, id string) (Grant, error)
	CreateGrant(ctx context.Context, grant Grant, maxPerInstall int) error
	DeleteGrant(ctx context.Context, id string) error
}

// MemoryStore is an in-memory Store implementation with strict concurrency
// safety for unit and integration tests.
type MemoryStore struct {
	mu            sync.Mutex
	installations map[string]Installation
	grants        map[string]Grant
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		installations: make(map[string]Installation),
		grants:        make(map[string]Grant),
	}
}

func (m *MemoryStore) GetInstallation(_ context.Context, id string) (Installation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.installations[id]
	if !ok {
		return Installation{}, errNotFound
	}
	if inst.Pending != nil {
		cp := *inst.Pending
		inst.Pending = &cp
	}
	return inst, nil
}

func (m *MemoryStore) CreateUnconfirmedInstallation(_ context.Context, inst Installation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.installations[inst.ID]; exists {
		return errConflict
	}
	if inst.Pending != nil {
		cp := *inst.Pending
		inst.Pending = &cp
	}
	m.installations[inst.ID] = inst
	return nil
}

func (m *MemoryStore) BeginChallenge(_ context.Context, id string, pending PendingChallenge, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.installations[id]
	if !ok {
		return errNotFound
	}
	cp := pending
	inst.Pending = &cp
	inst.UpdatedAt = now
	m.installations[id] = inst
	return nil
}

func (m *MemoryStore) ConfirmChallenge(_ context.Context, id, requestID, nonceHash string, now time.Time) (Installation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.installations[id]
	if !ok {
		return Installation{}, errNotFound
	}
	if inst.Pending == nil || inst.Pending.RequestID != requestID || inst.Pending.NonceHash != nonceHash {
		return Installation{}, errConflict
	}
	if now.After(inst.Pending.ExpiresAt) {
		inst.Pending = nil
		m.installations[id] = inst
		return Installation{}, errConflict
	}
	inst.Platform = inst.Pending.Platform
	inst.Address = inst.Pending.Address
	inst.AddressGen++
	inst.AddressDead = false
	inst.Pending = nil
	inst.UpdatedAt = now
	inst.ExpiresAt = now.Add(installationTTL)
	m.installations[id] = inst
	return inst, nil
}

func (m *MemoryStore) MarkAddressDead(_ context.Context, id string, attemptedGen int64, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.installations[id]
	if !ok {
		return nil
	}
	if inst.AddressGen != attemptedGen {
		return nil
	}
	inst.AddressDead = true
	inst.UpdatedAt = now
	m.installations[id] = inst
	return nil
}

func (m *MemoryStore) GetGrant(_ context.Context, id string) (Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[id]
	if !ok {
		return Grant{}, errNotFound
	}
	return g, nil
}

func (m *MemoryStore) CreateGrant(_ context.Context, grant Grant, maxPerInstall int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, existing := range m.grants {
		if existing.InstallationID == grant.InstallationID && existing.ExpiresAt.After(grant.CreatedAt) {
			count++
		}
	}
	if count >= maxPerInstall {
		return errTooManyGrants
	}
	m.grants[grant.ID] = grant
	return nil
}

func (m *MemoryStore) DeleteGrant(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.grants, id)
	return nil
}

// FirestoreStore talks directly to Firestore REST API v1 using GCP Application
// Default Credentials (no static JSON key file, zero extra Go dependencies).
type FirestoreStore struct {
	projectID string
	database  string
	baseURL   string
	tokens    oauth2.TokenSource
	client    *http.Client
}

func NewFirestoreStore(projectID, database string, tokens oauth2.TokenSource) *FirestoreStore {
	if database == "" {
		database = "(default)"
	}
	return &FirestoreStore{
		projectID: projectID,
		database:  database,
		baseURL:   "https://firestore.googleapis.com/v1",
		tokens:    tokens,
		client:    &http.Client{Timeout: 10 * time.Second},
	}
}

func (f *FirestoreStore) docPath(collection, id string) string {
	return fmt.Sprintf("projects/%s/databases/%s/documents/%s/%s",
		url.PathEscape(f.projectID), url.PathEscape(f.database),
		url.PathEscape(collection), url.PathEscape(id))
}

func (f *FirestoreStore) docURL(collection, id string) string {
	return f.baseURL + "/" + f.docPath(collection, id)
}

func (f *FirestoreStore) do(ctx context.Context, method, rawURL string, body any) (int, []byte, error) {
	tok, err := f.tokens.Token()
	if err != nil {
		return 0, nil, fmt.Errorf("firestore token: %w", err)
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBytes, nil
}

// isFirestoreConflict detects Firestore REST precondition/CAS conflicts.
// Google's gRPC FAILED_PRECONDITION maps to HTTP 400 with status
// "FAILED_PRECONDITION" (in addition to 409 ALREADY_EXISTS / ABORTED and 412).
func isFirestoreConflict(status int, body []byte) bool {
	if status == http.StatusConflict || status == http.StatusPreconditionFailed {
		return true
	}
	if status == http.StatusBadRequest {
		var errEnv struct {
			Error struct {
				Status string `json:"status"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &errEnv) == nil && errEnv.Error.Status == "FAILED_PRECONDITION" {
			return true
		}
	}
	return false
}

type fsDoc struct {
	Name       string           `json:"name,omitempty"`
	Fields     map[string]fsVal `json:"fields"`
	UpdateTime string           `json:"updateTime,omitempty"`
}

type fsVal struct {
	StringValue    *string   `json:"stringValue,omitempty"`
	IntegerValue   *string   `json:"integerValue,omitempty"`
	BooleanValue   *bool     `json:"booleanValue,omitempty"`
	TimestampValue *string   `json:"timestampValue,omitempty"`
	MapValue       *fsMapVal `json:"mapValue,omitempty"`
	NullValue      *string   `json:"nullValue,omitempty"`
}

type fsMapVal struct {
	Fields map[string]fsVal `json:"fields"`
}

func fsStr(s string) fsVal { return fsVal{StringValue: &s} }
func fsInt(n int64) fsVal  { s := strconv.FormatInt(n, 10); return fsVal{IntegerValue: &s} }
func fsBool(b bool) fsVal  { return fsVal{BooleanValue: &b} }
func fsTime(t time.Time) fsVal {
	s := t.UTC().Format(time.RFC3339Nano)
	return fsVal{TimestampValue: &s}
}
func fsNull() fsVal { s := "NULL_VALUE"; return fsVal{NullValue: &s} }

func getStr(m map[string]fsVal, k string) string {
	if v, ok := m[k]; ok && v.StringValue != nil {
		return *v.StringValue
	}
	return ""
}
func getInt(m map[string]fsVal, k string) int64 {
	if v, ok := m[k]; ok && v.IntegerValue != nil {
		n, _ := strconv.ParseInt(*v.IntegerValue, 10, 64)
		return n
	}
	return 0
}
func getBool(m map[string]fsVal, k string) bool {
	if v, ok := m[k]; ok && v.BooleanValue != nil {
		return *v.BooleanValue
	}
	return false
}
func getTime(m map[string]fsVal, k string) time.Time {
	if v, ok := m[k]; ok && v.TimestampValue != nil {
		t, _ := time.Parse(time.RFC3339Nano, *v.TimestampValue)
		return t
	}
	return time.Time{}
}

func encodePending(p *PendingChallenge) fsVal {
	if p == nil {
		return fsNull()
	}
	return fsVal{MapValue: &fsMapVal{Fields: map[string]fsVal{
		"requestId": fsStr(p.RequestID),
		"nonceHash": fsStr(p.NonceHash),
		"platform":  fsStr(p.Platform),
		"address":   fsStr(p.Address),
		"expiresAt": fsTime(p.ExpiresAt),
	}}}
}

func encodeInstallation(inst Installation) fsDoc {
	return fsDoc{Fields: map[string]fsVal{
		"mgmtSecretHash": fsStr(inst.MgmtSecretHash),
		"platform":       fsStr(inst.Platform),
		"address":        fsStr(inst.Address),
		"addressGen":     fsInt(inst.AddressGen),
		"addressDead":    fsBool(inst.AddressDead),
		"pending":        encodePending(inst.Pending),
		"updatedAt":      fsTime(inst.UpdatedAt),
		"expiresAt":      fsTime(inst.ExpiresAt),
	}}
}

func decodeInstallation(id string, doc fsDoc) Installation {
	inst := Installation{
		ID:             id,
		MgmtSecretHash: getStr(doc.Fields, "mgmtSecretHash"),
		Platform:       getStr(doc.Fields, "platform"),
		Address:        getStr(doc.Fields, "address"),
		AddressGen:     getInt(doc.Fields, "addressGen"),
		AddressDead:    getBool(doc.Fields, "addressDead"),
		UpdatedAt:      getTime(doc.Fields, "updatedAt"),
		ExpiresAt:      getTime(doc.Fields, "expiresAt"),
	}
	if p, ok := doc.Fields["pending"]; ok && p.MapValue != nil {
		pf := p.MapValue.Fields
		inst.Pending = &PendingChallenge{
			RequestID: getStr(pf, "requestId"),
			NonceHash: getStr(pf, "nonceHash"),
			Platform:  getStr(pf, "platform"),
			Address:   getStr(pf, "address"),
			ExpiresAt: getTime(pf, "expiresAt"),
		}
	}
	return inst
}

func (f *FirestoreStore) getInstallationDoc(ctx context.Context, id string) (Installation, string, error) {
	status, raw, err := f.do(ctx, http.MethodGet, f.docURL("installations", id), nil)
	if err != nil {
		return Installation{}, "", err
	}
	if status == http.StatusNotFound {
		return Installation{}, "", errNotFound
	}
	if status != http.StatusOK {
		return Installation{}, "", fmt.Errorf("firestore get installation: status %d", status)
	}
	var doc fsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Installation{}, "", err
	}
	return decodeInstallation(id, doc), doc.UpdateTime, nil
}

func (f *FirestoreStore) GetInstallation(ctx context.Context, id string) (Installation, error) {
	inst, _, err := f.getInstallationDoc(ctx, id)
	return inst, err
}

func (f *FirestoreStore) CreateUnconfirmedInstallation(ctx context.Context, inst Installation) error {
	u := f.docURL("installations", inst.ID) + "?currentDocument.exists=false"
	status, body, err := f.do(ctx, http.MethodPatch, u, encodeInstallation(inst))
	if err != nil {
		return err
	}
	if isFirestoreConflict(status, body) {
		return errConflict
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("firestore create installation: status %d", status)
	}
	return nil
}

func (f *FirestoreStore) BeginChallenge(ctx context.Context, id string, pending PendingChallenge, now time.Time) error {
	_, updateTime, err := f.getInstallationDoc(ctx, id)
	if err != nil {
		return err
	}
	doc := fsDoc{Fields: map[string]fsVal{
		"pending":   encodePending(&pending),
		"updatedAt": fsTime(now),
	}}
	u := f.docURL("installations", id) +
		"?updateMask.fieldPaths=pending&updateMask.fieldPaths=updatedAt&currentDocument.updateTime=" +
		url.QueryEscape(updateTime)
	status, body, err := f.do(ctx, http.MethodPatch, u, doc)
	if err != nil {
		return err
	}
	if isFirestoreConflict(status, body) {
		return errConflict
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("firestore begin challenge: status %d", status)
	}
	return nil
}

func (f *FirestoreStore) patchInstallationIfUnchanged(ctx context.Context, inst Installation, updateTime string, fields ...string) error {
	var q strings.Builder
	q.WriteString("?currentDocument.updateTime=")
	q.WriteString(url.QueryEscape(updateTime))
	for _, field := range fields {
		q.WriteString("&updateMask.fieldPaths=")
		q.WriteString(url.QueryEscape(field))
	}
	status, body, err := f.do(ctx, http.MethodPatch, f.docURL("installations", inst.ID)+q.String(), encodeInstallation(inst))
	if err != nil {
		return err
	}
	if isFirestoreConflict(status, body) {
		return errConflict
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("firestore patch installation: status %d", status)
	}
	return nil
}

func (f *FirestoreStore) ConfirmChallenge(ctx context.Context, id, requestID, nonceHash string, now time.Time) (Installation, error) {
	inst, updateTime, err := f.getInstallationDoc(ctx, id)
	if err != nil {
		return Installation{}, err
	}
	if inst.Pending == nil || inst.Pending.RequestID != requestID || inst.Pending.NonceHash != nonceHash {
		return Installation{}, errConflict
	}
	if now.After(inst.Pending.ExpiresAt) {
		return Installation{}, errConflict
	}
	inst.Platform = inst.Pending.Platform
	inst.Address = inst.Pending.Address
	inst.AddressGen++
	inst.AddressDead = false
	inst.Pending = nil
	inst.UpdatedAt = now
	inst.ExpiresAt = now.Add(installationTTL)
	if err := f.patchInstallationIfUnchanged(ctx, inst, updateTime,
		"platform", "address", "addressGen", "addressDead", "pending", "updatedAt", "expiresAt"); err != nil {
		return Installation{}, err
	}
	return inst, nil
}

func (f *FirestoreStore) MarkAddressDead(ctx context.Context, id string, attemptedGen int64, now time.Time) error {
	// Retry once on CAS conflict so a concurrent BeginChallenge (which changes
	// updateTime without changing AddressGen) does not suppress marking a dead
	// address, while a concurrent rotation (which increments AddressGen) wins.
	for range 2 {
		inst, updateTime, err := f.getInstallationDoc(ctx, id)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if inst.AddressGen != attemptedGen || inst.AddressDead {
			return nil
		}
		inst.AddressDead = true
		inst.UpdatedAt = now
		err = f.patchInstallationIfUnchanged(ctx, inst, updateTime, "addressDead", "updatedAt")
		if errors.Is(err, errConflict) {
			continue
		}
		return err
	}
	return nil
}

func (f *FirestoreStore) GetGrant(ctx context.Context, id string) (Grant, error) {
	status, raw, err := f.do(ctx, http.MethodGet, f.docURL("grants", id), nil)
	if err != nil {
		return Grant{}, err
	}
	if status == http.StatusNotFound {
		return Grant{}, errNotFound
	}
	if status != http.StatusOK {
		return Grant{}, fmt.Errorf("firestore get grant: status %d", status)
	}
	var doc fsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Grant{}, err
	}
	return Grant{
		ID:             id,
		InstallationID: getStr(doc.Fields, "installationId"),
		SendSecretHash: getStr(doc.Fields, "sendSecretHash"),
		CreatedAt:      getTime(doc.Fields, "createdAt"),
		ExpiresAt:      getTime(doc.Fields, "expiresAt"),
	}, nil
}

func (f *FirestoreStore) CreateGrant(ctx context.Context, grant Grant, maxPerInstall int) error {
	// Filter expired grants in the query itself so delayed Firestore TTL
	// deletion never causes expired grants to crowd out the active cap.
	queryURL := fmt.Sprintf("%s/projects/%s/databases/%s/documents:runQuery",
		f.baseURL, url.PathEscape(f.projectID), url.PathEscape(f.database))
	queryBody := map[string]any{
		"structuredQuery": map[string]any{
			"from": []map[string]any{{"collectionId": "grants"}},
			"where": map[string]any{
				"compositeFilter": map[string]any{
					"op": "AND",
					"filters": []map[string]any{
						{
							"fieldFilter": map[string]any{
								"field": map[string]any{"fieldPath": "installationId"},
								"op":    "EQUAL",
								"value": fsStr(grant.InstallationID),
							},
						},
						{
							"fieldFilter": map[string]any{
								"field": map[string]any{"fieldPath": "expiresAt"},
								"op":    "GREATER_THAN",
								"value": fsTime(grant.CreatedAt),
							},
						},
					},
				},
			},
			"select": map[string]any{
				"fields": []map[string]any{{"fieldPath": "expiresAt"}},
			},
			"limit": maxPerInstall,
		},
	}
	status, raw, err := f.do(ctx, http.MethodPost, queryURL, queryBody)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("firestore count grants: status %d", status)
	}
	var rows []struct {
		Document *fsDoc `json:"document"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return err
	}
	active := 0
	for _, row := range rows {
		if row.Document != nil && getTime(row.Document.Fields, "expiresAt").After(grant.CreatedAt) {
			active++
		}
	}
	if active >= maxPerInstall {
		return errTooManyGrants
	}
	doc := fsDoc{Fields: map[string]fsVal{
		"installationId": fsStr(grant.InstallationID),
		"sendSecretHash": fsStr(grant.SendSecretHash),
		"createdAt":      fsTime(grant.CreatedAt),
		"expiresAt":      fsTime(grant.ExpiresAt),
	}}
	u := f.docURL("grants", grant.ID) + "?currentDocument.exists=false"
	status, body, err := f.do(ctx, http.MethodPatch, u, doc)
	if err != nil {
		return err
	}
	if isFirestoreConflict(status, body) {
		return errConflict
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("firestore create grant: status %d", status)
	}
	return nil
}

func (f *FirestoreStore) DeleteGrant(ctx context.Context, id string) error {
	status, _, err := f.do(ctx, http.MethodDelete, f.docURL("grants", id), nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || (status >= 200 && status < 300) {
		return nil
	}
	return fmt.Errorf("firestore delete grant: status %d", status)
}

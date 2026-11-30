package provideraccounts

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
)

const (
	stateFilename = "provider-accounts.json"
	stateVersion  = 1
)

// Account is safe frontend-facing metadata for one native provider login.
// Credential material is deliberately absent.
//
// OrgID / OrgName identify the organization (Claude) or ChatGPT workspace
// (Codex) the login belongs to. One email can hold a separate login per
// organization, so (Email, OrgID) is the identity pair — see
// identity_match.go for the matching lattice and why blank means unknown.
// Both fields are additive to the v1 shape: stores written before org
// capture load with blanks and enrich on the next adoption, and an older
// build reading a newer file simply drops them until re-enriched.
type Account struct {
	ID               string `json:"id"`
	Provider         string `json:"provider"`
	Email            string `json:"email,omitempty"`
	OrgID            string `json:"orgId,omitempty"`
	OrgName          string `json:"orgName,omitempty"`
	DisplayName      string `json:"displayName,omitempty"`
	SubscriptionType string `json:"subscriptionType,omitempty"`
	TokenSource      string `json:"tokenSource,omitempty"`
	APIProvider      string `json:"apiProvider,omitempty"`
	// RefreshTokenExpiresAt is when this login's OAuth session ends, in epoch
	// milliseconds, as the provider recorded it beside the credential. It is
	// metadata, not credential material: a deadline names no token and grants
	// nothing, so it belongs in this file while the bytes it describes never
	// do.
	//
	// Claude only, and 0 means unknown — an account saved before the field
	// was captured, a credential written by a CLI that does not record it, or
	// any Codex account. Unknown is never read as expired; see
	// NoteRefreshTokenExpiry for who keeps it current.
	RefreshTokenExpiresAt int64                        `json:"refreshTokenExpiresAt,omitempty"`
	AddedAt               int64                        `json:"addedAt"`
	RateLimits            *provider.RateLimitsSnapshot `json:"rateLimits,omitempty"`
	// UsageResets is the resets the account's last reading named, for the
	// card to offer; nil before any reading spoke about them. SetUsageResets
	// is its only writer, and every other write of the row carries it over.
	UsageResets *UsageResets `json:"usageResets,omitempty"`
	// OrgNameReported is write intent, never stored state: the write carries
	// a provider answer whose blank OrgName means "no organization name"
	// (provider.AccountInfo.OrgNameReported), so it clears the saved one
	// (mergeOrgFields). Rows the store keeps or returns never carry it.
	OrgNameReported bool `json:"-"`
}

// ClaudeCatalogRecord is one account's persisted Claude model answer, together
// with the identity of the binary that produced it. A model list is a claim
// about a binary, so a record whose binary no longer matches is evidence about
// software that is gone and is never served.
//
// Deliberately NOT a field on Account: Account is the frontend-facing account
// card, and a model catalog on it would ride every card and every account
// event to every client for data the picker already reads from
// GetModelsForProvider. It lives beside the accounts instead, keyed by id.
type ClaudeCatalogRecord struct {
	// Binary, WorkDir and EnvFingerprint are the probe identity that
	// answered (provider.ProbeCacheKey, ProbeKey below), the account apart.
	// Binary is the configured path (Settings.ClaudeBinaryPath as the app
	// resolves it), which is also the dimension the catalog is dropped by.
	// A record is served only under the identity it names, so an answer
	// captured under another custom environment is never seeded as this
	// one's.
	Binary         string `json:"binary"`
	WorkDir        string `json:"workDir"`
	EnvFingerprint string `json:"envFingerprint,omitempty"`
	// ResolvedPath is Binary after LookPath and EvalSymlinks, with Size and
	// ModUnixNano describing that file. Together they are the same identity
	// the provider-binary watcher compares, so an in-place upgrade under an
	// unchanged path invalidates the record.
	ResolvedPath string `json:"resolvedPath"`
	Size         int64  `json:"size"`
	ModUnixNano  int64  `json:"modUnixNano"`
	// ProbedAt is when the answer was captured, in epoch milliseconds.
	ProbedAt int64 `json:"probedAt"`
	// Wire is the rows the probe reported; Learned is what the identity's
	// answers reported beyond the shipped catalog (claudemodels.Snapshot),
	// which survives a wire that omits it.
	Wire    []claude.WireModel   `json:"wire"`
	Learned []provider.ModelInfo `json:"learned,omitempty"`
}

// ClaudeCatalogRecordFor is the record of a probe that answered as key,
// before the binary's resolved file is stamped on it.
func ClaudeCatalogRecordFor(key provider.ProbeCacheKey) ClaudeCatalogRecord {
	return ClaudeCatalogRecord{Binary: key.Binary, WorkDir: key.WorkDir, EnvFingerprint: key.EnvFingerprint}
}

// ProbeKey is the probe identity that produced the record, filed under
// accountID.
func (r ClaudeCatalogRecord) ProbeKey(accountID string) provider.ProbeCacheKey {
	return provider.ProbeCacheKey{Binary: r.Binary, AccountID: accountID, WorkDir: r.WorkDir, EnvFingerprint: r.EnvFingerprint}
}

// ProviderState is the persisted account set and current selection for one
// provider.
type ProviderState struct {
	ActiveAccountID string    `json:"activeAccountId,omitempty"`
	Generation      uint64    `json:"generation"`
	Accounts        []Account `json:"accounts"`
	// ClaudeCatalogs is the last probe-reported model answer per account id,
	// for the Claude provider only. Backend state beside the account rows
	// rather than on them: no client reads it, and the account card must not
	// carry a copy of the model catalog.
	//
	// An entry is only meaningful while its account is listed, so Remove
	// deletes it. It is the one forget site because Remove is the only path
	// that shrinks Accounts.
	ClaudeCatalogs map[string]ClaudeCatalogRecord `json:"claudeCatalogs,omitempty"`
	// AutoSwitchOff holds the accounts taken out of the auto-switch pool,
	// keyed by account id, with only true entries. Every other saved account
	// is in the pool. Beside the rows so a rebuilt row keeps it; Remove
	// forgets it.
	AutoSwitchOff map[string]bool `json:"autoSwitchOff,omitempty"`
	// AutoSelected is true only while auto-switch made the current selection.
	// selectAccount is the one writer of the selection and keeps it true to
	// that.
	AutoSelected bool `json:"autoSelected,omitempty"`
	// PendingResets holds each account's unsettled usage-reset spend
	// (PendingReset says what ends one). Backend state: a key is no business
	// of a client's. Remove forgets it.
	PendingResets map[string]PendingReset `json:"pendingResets,omitempty"`
	// ReservedSlots holds the ids ReserveAccountID minted whose row does not
	// exist yet, each with the data root and provider home it was reserved
	// under (reserved_slots.go). Inserting the row clears its id.
	ReservedSlots map[string]ReservedSlot `json:"reservedSlots,omitempty"`
}

// selectAccount makes accountID the selection and records whether
// auto-switch made it. Re-selecting the selected account changes nothing.
// It reports whether the selection changed.
func (state *ProviderState) selectAccount(accountID string, auto bool) bool {
	if state.ActiveAccountID == accountID {
		return false
	}
	state.ActiveAccountID = accountID
	state.AutoSelected = auto
	return true
}

type persistedState struct {
	Version int `json:"version"`
	// ProviderHome is the user home directory this store first ran against,
	// written once by ClaimProviderHome. This build reads nothing from it;
	// it is kept because earlier releases that open this data root (a
	// downgrade) read it and delete no unlisted slot under any other home.
	ProviderHome string                   `json:"providerHome,omitempty"`
	Providers    map[string]ProviderState `json:"providers"`
}

// Store persists account metadata only. It is safe for concurrent probe,
// login, switch, and rate-limit goroutines.
type Store struct {
	mu   sync.RWMutex
	path string
	// root is the absolute directory holding path: the data root that a
	// reservation made here names (reserved_slots.go).
	root  string
	state persistedState
	// guard, when set, may refuse a write that changes a provider's selected
	// account (GuardSelection).
	guard func(providerName, from, to string) error
}

// GuardSelection has every write that changes a provider's selected account
// ask guard first, under the store's lock; an error refuses the write and is
// its error. The account manager sets it once, before the store is shared.
func (s *Store) GuardSelection(guard func(providerName, from, to string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guard = guard
}

// selectLocked is selectAccount behind the guard: it reports whether the
// selection changed, or the guard's refusal. The caller holds mu.
func (s *Store) selectLocked(providerName string, state *ProviderState, accountID string, auto bool) (bool, error) {
	if state.ActiveAccountID != accountID && s.guard != nil {
		if err := s.guard(providerName, state.ActiveAccountID, accountID); err != nil {
			return false, err
		}
	}
	return state.selectAccount(accountID, auto), nil
}

func NewStore(configDir string) (*Store, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("provideraccounts: empty config directory")
	}
	root, err := filepath.Abs(configDir)
	if err != nil {
		return nil, fmt.Errorf("provideraccounts: resolve config directory: %w", err)
	}
	s := &Store{
		path: filepath.Join(root, stateFilename),
		root: root,
		state: persistedState{
			Version:   stateVersion,
			Providers: make(map[string]ProviderState),
		},
	}
	var loaded persistedState
	found, err := atomicfile.ReadJSON(s.path, &loaded)
	if err != nil {
		return nil, fmt.Errorf("provideraccounts: load metadata: %w", err)
	}
	if !found {
		return s, nil
	}
	if loaded.Version != stateVersion {
		return nil, fmt.Errorf("provideraccounts: unsupported metadata version %d", loaded.Version)
	}
	if loaded.Providers == nil {
		loaded.Providers = make(map[string]ProviderState)
	}
	s.state = loaded
	return s, nil
}

// List returns one provider's accounts in the order the user keeps them: new
// accounts are appended and only Reorder moves them, so neither a switch nor
// a sign-in reshuffles the cards.
func (s *Store) List(providerName string, now time.Time) []Account {
	s.mu.RLock()
	state := s.state.Providers[providerName]
	accounts := cloneAccounts(state.Accounts)
	s.mu.RUnlock()
	for i := range accounts {
		accounts[i].RateLimits = resetExpiredLimits(accounts[i].RateLimits, now)
	}
	return accounts
}

func (s *Store) Active(providerName string, now time.Time) (Account, bool) {
	s.mu.RLock()
	state := s.state.Providers[providerName]
	for _, account := range state.Accounts {
		if account.ID == state.ActiveAccountID {
			out := cloneAccount(account)
			s.mu.RUnlock()
			out.RateLimits = resetExpiredLimits(out.RateLimits, now)
			return out, true
		}
	}
	s.mu.RUnlock()
	return Account{}, false
}

func (s *Store) Get(providerName, accountID string, now time.Time) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, account := range s.state.Providers[providerName].Accounts {
		if account.ID == accountID {
			out := cloneAccount(account)
			out.RateLimits = resetExpiredLimits(out.RateLimits, now)
			return out, true
		}
	}
	return Account{}, false
}

func (s *Store) Generation(providerName string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Providers[providerName].Generation
}

// ErrAccountIDMismatch reports that the supplied account ID is not the
// one this provider already uses for that identity. Callers write the
// credential slot before committing metadata, so silently substituting
// the stored ID would leave the credential in one slot and the metadata
// pointing at another. Resolve the ID with FindByIdentity first.
var ErrAccountIDMismatch = errors.New("provideraccounts: account id does not match the saved account for this identity")

// UpsertAndActivate registers account and makes it current. The caller
// owns credential-file activation and must call this only after that
// succeeds.
//
// An identity already registered under a different ID is an error, not a
// silent merge: the caller has by then written a credential under the ID
// it supplied, and quietly returning a different one strands those bytes
// in an unreferenced slot while the real account keeps a stale
// credential. Use FindByIdentity to resolve the ID before writing.
// Same-email accounts may coexist only with distinct non-blank org ids
// (conflictsWithSaved), and a saved account's org can never change
// (mergeOrgFields).
func (s *Store) UpsertAndActivate(account Account) (Account, error) {
	return s.upsertAndActivate(account, false)
}

// UpsertAndActivateCredential is UpsertAndActivate for a verified canonical
// credential replacement. It advances the selection generation even when the
// provider identity is unchanged so auth-caching processes (Codex app-server)
// reconnect before their next turn.
func (s *Store) UpsertAndActivateCredential(account Account) (Account, error) {
	return s.upsertAndActivate(account, true)
}

func (s *Store) upsertAndActivate(
	account Account,
	credentialChanged bool,
) (Account, error) {
	if err := validateAccount(account); err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[account.Provider]
	state := cloneProviderState(previous)
	now := time.Now().UnixMilli()
	index := indexOfAccount(state.Accounts, account.ID)
	if index >= 0 {
		// Merge over the saved row BEFORE the conflict scan: a blank
		// incoming org means unknown and inherits the saved value, and
		// only the merged identity can be judged against siblings.
		existing := state.Accounts[index]
		merged, err := mergeOrgFields(account, existing)
		if err != nil {
			return Account{}, err
		}
		account = merged
		account.AddedAt = existing.AddedAt
		if account.RateLimits == nil {
			account.RateLimits = existing.RateLimits
		}
		account.UsageResets = existing.UsageResets
		account.RefreshTokenExpiresAt = mergeRefreshTokenExpiry(account, existing)
	} else {
		// SetUsageResets is the only writer of a row's list.
		account.UsageResets = nil
		if account.AddedAt == 0 {
			account.AddedAt = now
		}
	}
	for i := range state.Accounts {
		if i != index && conflictsWithSaved(account, state.Accounts[i]) {
			return Account{}, fmt.Errorf(
				"%w: %s account %q is saved as %q",
				ErrAccountIDMismatch,
				account.Provider,
				account.ID,
				state.Accounts[i].ID,
			)
		}
	}
	if index >= 0 {
		state.Accounts[index] = cloneAccount(account)
	} else {
		state.Accounts = append(state.Accounts, cloneAccount(account))
		state.clearReservation(account.ID)
	}
	selected, err := s.selectLocked(account.Provider, &state, account.ID, false)
	if err != nil {
		return Account{}, err
	}
	if selected || credentialChanged {
		state.Generation++
	}
	s.state.Providers[account.Provider] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, account.Provider, previous, existed)
		return Account{}, err
	}
	return cloneAccount(account), nil
}

// CollapseToSingleAccount ensures a single-account provider holds at most one
// metadata row (keeping the active account, or the first saved account if none
// is active), clears legacy reservations and auto-switch flags, and persists
// atomically when anything changed.
func (s *Store) CollapseToSingleAccount(providerName string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[providerName]
	if !existed {
		return false, nil
	}
	if len(previous.Accounts) <= 1 &&
		!previous.AutoSelected &&
		len(previous.AutoSwitchOff) == 0 &&
		len(previous.ReservedSlots) == 0 &&
		(len(previous.Accounts) == 0 || previous.ActiveAccountID == previous.Accounts[0].ID) {
		return false, nil
	}
	state := cloneProviderState(previous)
	if len(state.Accounts) > 0 {
		keepIdx := 0
		if idx := indexOfAccount(state.Accounts, state.ActiveAccountID); idx >= 0 {
			keepIdx = idx
		}
		kept := cloneAccount(state.Accounts[keepIdx])
		state.Accounts = []Account{kept}
		state.ActiveAccountID = kept.ID
	} else {
		state.ActiveAccountID = ""
	}
	state.AutoSelected = false
	state.AutoSwitchOff = nil
	state.ReservedSlots = nil
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return false, err
	}
	return true, nil
}

// UpsertSingleAccount records the one observed native login for a
// single-account provider. If an account row already exists for the same
// identity (same email, or either side blank), its metadata is updated in
// place; if the user signed into a different email outside AO, the single row
// is replaced and Generation advances. credentialChanged also advances
// Generation when a fresh login replaced the previous credential.
func (s *Store) UpsertSingleAccount(account Account, credentialChanged bool) (Account, bool, error) {
	if err := validateAccount(account); err != nil {
		return Account{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[account.Provider]
	state := cloneProviderState(previous)
	now := time.Now().UnixMilli()

	var (
		replacedIdentity bool
		existing         Account
		hasExisting      bool
	)
	if len(state.Accounts) > 0 {
		idx := indexOfAccount(state.Accounts, state.ActiveAccountID)
		if idx < 0 {
			idx = 0
		}
		existing = state.Accounts[idx]
		hasExisting = true
	}

	if hasExisting {
		prevEmail := strings.ToLower(strings.TrimSpace(existing.Email))
		nextEmail := strings.ToLower(strings.TrimSpace(account.Email))
		if prevEmail != "" && nextEmail != "" && prevEmail != nextEmail {
			replacedIdentity = true
			if account.AddedAt == 0 {
				account.AddedAt = now
			}
			account.UsageResets = nil
		} else {
			account.ID = existing.ID
			account.AddedAt = existing.AddedAt
			if strings.TrimSpace(account.Email) == "" {
				account.Email = existing.Email
			}
			if strings.TrimSpace(account.DisplayName) == "" {
				account.DisplayName = existing.DisplayName
			}
			if strings.TrimSpace(account.SubscriptionType) == "" {
				account.SubscriptionType = existing.SubscriptionType
			}
			if strings.TrimSpace(account.TokenSource) == "" {
				account.TokenSource = existing.TokenSource
			}
			if strings.TrimSpace(account.APIProvider) == "" {
				account.APIProvider = existing.APIProvider
			}
			if account.RateLimits == nil {
				account.RateLimits = existing.RateLimits
			}
			account.UsageResets = nil
		}
	} else {
		if account.AddedAt == 0 {
			account.AddedAt = now
		}
		account.UsageResets = nil
	}

	changed := !hasExisting ||
		replacedIdentity ||
		credentialChanged ||
		len(state.Accounts) != 1 ||
		state.ActiveAccountID != account.ID ||
		state.AutoSelected ||
		len(state.AutoSwitchOff) > 0 ||
		len(state.ReservedSlots) > 0 ||
		existing.Email != account.Email ||
		existing.DisplayName != account.DisplayName ||
		existing.SubscriptionType != account.SubscriptionType ||
		existing.TokenSource != account.TokenSource ||
		existing.APIProvider != account.APIProvider

	if !changed {
		return cloneAccount(existing), false, nil
	}

	state.Accounts = []Account{cloneAccount(account)}
	state.ActiveAccountID = account.ID
	state.AutoSelected = false
	state.AutoSwitchOff = nil
	state.ReservedSlots = nil
	if !hasExisting || replacedIdentity || credentialChanged {
		state.Generation++
	}
	s.state.Providers[account.Provider] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, account.Provider, previous, existed)
		return Account{}, false, err
	}
	return cloneAccount(account), true, nil
}

// Add saves a new account after the provider's existing ones without
// changing the selection. The caller has already written the account's
// credential slot. An identity that is already saved is an error for the
// reason UpsertAndActivate gives: the caller resolves existing accounts with
// FindByIdentity first and updates them through UpdateMetadata.
func (s *Store) Add(account Account) (Account, error) {
	if err := validateAccount(account); err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[account.Provider]
	state := cloneProviderState(previous)
	if indexOfAccount(state.Accounts, account.ID) >= 0 {
		return Account{}, fmt.Errorf(
			"provideraccounts: account %q is already saved for %s",
			account.ID,
			account.Provider,
		)
	}
	for i := range state.Accounts {
		if conflictsWithSaved(account, state.Accounts[i]) {
			return Account{}, fmt.Errorf(
				"%w: %s account %q is saved as %q",
				ErrAccountIDMismatch,
				account.Provider,
				account.ID,
				state.Accounts[i].ID,
			)
		}
	}
	if account.AddedAt == 0 {
		account.AddedAt = time.Now().UnixMilli()
	}
	// SetUsageResets is the only writer of a row's list.
	account.UsageResets = nil
	state.Accounts = append(state.Accounts, cloneAccount(account))
	state.clearReservation(account.ID)
	s.state.Providers[account.Provider] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, account.Provider, previous, existed)
		return Account{}, err
	}
	return cloneAccount(account), nil
}

// ErrAccountOrderStale reports a reorder that does not name exactly the saved
// accounts, which means the caller's listing is out of date.
var ErrAccountOrderStale = errors.New("provideraccounts: the account list changed; reload and try again")

// Reorder sets the order List returns. accountIDs must name every saved
// account for the provider exactly once. The selection and generation are
// untouched: order is presentation, not an account change.
func (s *Store) Reorder(providerName string, accountIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	if len(accountIDs) != len(state.Accounts) {
		return ErrAccountOrderStale
	}
	ordered := make([]Account, 0, len(accountIDs))
	seen := make(map[string]bool, len(accountIDs))
	for _, id := range accountIDs {
		index := indexOfAccount(state.Accounts, id)
		if index < 0 || seen[id] {
			return ErrAccountOrderStale
		}
		seen[id] = true
		ordered = append(ordered, state.Accounts[index])
	}
	state.Accounts = ordered
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return err
	}
	return nil
}

// Activate selects a saved account for a person or an outside login. The
// caller owns credential activation and calls this only after it succeeds.
func (s *Store) Activate(providerName, accountID string) (Account, error) {
	return s.activate(providerName, accountID, false)
}

// ActivateAuto is Activate for a selection auto-switch made. It records the
// selection as automatic until another selection replaces it.
func (s *Store) ActivateAuto(providerName, accountID string) (Account, error) {
	return s.activate(providerName, accountID, true)
}

func (s *Store) activate(providerName, accountID string, auto bool) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	for i := range state.Accounts {
		if state.Accounts[i].ID != accountID {
			continue
		}
		selected, err := s.selectLocked(providerName, &state, accountID, auto)
		if err != nil {
			return Account{}, err
		}
		if selected {
			state.Generation++
		}
		s.state.Providers[providerName] = state
		if err := s.saveLocked(); err != nil {
			restoreProviderState(s.state.Providers, providerName, previous, existed)
			return Account{}, err
		}
		return cloneAccount(state.Accounts[i]), nil
	}
	return Account{}, fmt.Errorf("provideraccounts: account %q not found for %s", accountID, providerName)
}

// AdvanceActiveCredential records that the selected account's canonical
// credential changed without changing the selected account. Auth-caching
// provider processes use the generation to reconnect before their next turn.
func (s *Store) AdvanceActiveCredential(providerName, accountID string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	if state.ActiveAccountID != accountID {
		return Account{}, fmt.Errorf(
			"provideraccounts: account %q is not active for %s",
			accountID,
			providerName,
		)
	}
	for i := range state.Accounts {
		if state.Accounts[i].ID != accountID {
			continue
		}
		state.Generation++
		s.state.Providers[providerName] = state
		if err := s.saveLocked(); err != nil {
			restoreProviderState(s.state.Providers, providerName, previous, existed)
			return Account{}, err
		}
		return cloneAccount(state.Accounts[i]), nil
	}
	return Account{}, fmt.Errorf(
		"provideraccounts: active account %q not found for %s",
		accountID,
		providerName,
	)
}

// Remove deletes one saved account and, when that account is active, moves the
// selection to replacementAccountID. An empty replacement is valid only when
// the removed account is the provider's final saved account. Credential
// activation/deletion is owned by the caller and must complete first.
func (s *Store) Remove(providerName, accountID, replacementAccountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	index := -1
	for i := range state.Accounts {
		if state.Accounts[i].ID == accountID {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("provideraccounts: account %q not found for %s", accountID, providerName)
	}

	removingActive := state.ActiveAccountID == accountID
	if !removingActive && replacementAccountID != "" {
		return errors.New("provideraccounts: replacement account is only valid when removing the active account")
	}
	if removingActive {
		replacementIndex := -1
		for i := range state.Accounts {
			if state.Accounts[i].ID == replacementAccountID {
				replacementIndex = i
				break
			}
		}
		switch {
		case len(state.Accounts) == 1 && replacementAccountID != "":
			return errors.New("provideraccounts: final account cannot have a replacement")
		case len(state.Accounts) > 1 && (replacementIndex < 0 || replacementIndex == index):
			return fmt.Errorf(
				"provideraccounts: replacement account %q not found for %s",
				replacementAccountID,
				providerName,
			)
		}
		if _, err := s.selectLocked(providerName, &state, replacementAccountID, false); err != nil {
			return err
		}
		state.Generation++
	}

	state.Accounts = append(state.Accounts[:index], state.Accounts[index+1:]...)
	// The one forget site for the per-account model catalog: Remove is the
	// only path that shrinks Accounts, and a record for an account that is
	// gone would be served to whoever reused its id.
	delete(state.ClaudeCatalogs, accountID)
	if len(state.ClaudeCatalogs) == 0 {
		state.ClaudeCatalogs = nil
	}
	// Same for the pool exclusion: an account added later under this id
	// starts in the pool.
	delete(state.AutoSwitchOff, accountID)
	if len(state.AutoSwitchOff) == 0 {
		state.AutoSwitchOff = nil
	}
	// And the unsettled reset spend: its key belongs to this account's
	// resets, which an account added later does not hold.
	delete(state.PendingResets, accountID)
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return err
	}
	return nil
}

// UpdateMetadata enriches one saved account without changing the active
// selection, generation, timestamps, or cached rate limits. It records what a
// provider identity answer reports about an already-attributed account. A
// write that leaves the row unchanged persists nothing.
func (s *Store) UpdateMetadata(account Account) (Account, error) {
	if err := validateAccount(account); err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[account.Provider]
	state := cloneProviderState(previous)
	index := indexOfAccount(state.Accounts, account.ID)
	if index < 0 {
		return Account{}, fmt.Errorf(
			"provideraccounts: account %q not found for %s",
			account.ID,
			account.Provider,
		)
	}
	existing := state.Accounts[index]
	// Merge before the conflict scan — see upsertAndActivate.
	merged, err := mergeOrgFields(account, existing)
	if err != nil {
		return Account{}, err
	}
	account = merged
	for i := range state.Accounts {
		if i != index && conflictsWithSaved(account, state.Accounts[i]) {
			return Account{}, fmt.Errorf(
				"provideraccounts: identity %q already belongs to account %q for %s",
				account.Email,
				state.Accounts[i].ID,
				account.Provider,
			)
		}
	}
	account.AddedAt = existing.AddedAt
	account.RateLimits = existing.RateLimits
	account.UsageResets = existing.UsageResets
	account.RefreshTokenExpiresAt = mergeRefreshTokenExpiry(account, existing)
	account.OrgNameReported = false
	if account == existing {
		// Observations repeat on every probe; an unchanged row is not
		// rewritten.
		return cloneAccount(existing), nil
	}
	state.Accounts[index] = cloneAccount(account)
	s.state.Providers[account.Provider] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, account.Provider, previous, existed)
		return Account{}, err
	}
	return cloneAccount(account), nil
}

// NoteRefreshTokenExpiry records when one account's OAuth session ends, as
// read from the credential bytes that account was just captured from or
// committed to. It is the ONLY authority on the field: it may set it, move it,
// and clear it, because it is the only caller that has looked at the
// credential. It changes no selection, generation, timestamp, or quota — a
// deadline the provider chose is not an account mutation.
//
// changed reports that the stored value actually moved, so a caller can skip
// republishing a card that did not change. A removed account is not an error:
// the metadata row can legitimately disappear under a credential transaction,
// and there is then nothing to record.
//
// mergeRefreshTokenExpiry is why identity-only writers cannot clear this by
// omission; keep new writers going through here instead.
func (s *Store) NoteRefreshTokenExpiry(
	providerName string,
	accountID string,
	expiresAt int64,
) (Account, bool, error) {
	if accountID == "" {
		return Account{}, false, nil
	}
	if expiresAt < 0 {
		expiresAt = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	index := indexOfAccount(state.Accounts, accountID)
	if index < 0 {
		return Account{}, false, nil
	}
	if state.Accounts[index].RefreshTokenExpiresAt == expiresAt {
		return cloneAccount(state.Accounts[index]), false, nil
	}
	state.Accounts[index].RefreshTokenExpiresAt = expiresAt
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return Account{}, false, err
	}
	return cloneAccount(state.Accounts[index]), true, nil
}

func (s *Store) RememberRateLimits(providerName, accountID string, snapshot provider.RateLimitsSnapshot) error {
	if accountID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	for i := range state.Accounts {
		if state.Accounts[i].ID != accountID {
			continue
		}
		copy := cloneSnapshot(snapshot)
		copy.Provider = providerName
		copy.AccountID = accountID
		state.Accounts[i].RateLimits = &copy
		s.state.Providers[providerName] = state
		if err := s.saveLocked(); err != nil {
			restoreProviderState(s.state.Providers, providerName, previous, existed)
			return err
		}
		return nil
	}
	return nil
}

// SetAutoSwitch puts one saved account in or out of the provider's
// auto-switch pool; a saved account is in it until taken out. The selection
// and generation are untouched. Setting the value it already has writes
// nothing.
func (s *Store) SetAutoSwitch(providerName, accountID string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	if indexOfAccount(previous.Accounts, accountID) < 0 {
		return fmt.Errorf("provideraccounts: account %q not found for %s", accountID, providerName)
	}
	if !previous.AutoSwitchOff[accountID] == enabled {
		return nil
	}
	state := cloneProviderState(previous)
	if enabled {
		delete(state.AutoSwitchOff, accountID)
		if len(state.AutoSwitchOff) == 0 {
			state.AutoSwitchOff = nil
		}
	} else {
		if state.AutoSwitchOff == nil {
			state.AutoSwitchOff = make(map[string]bool, 1)
		}
		state.AutoSwitchOff[accountID] = true
	}
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return err
	}
	return nil
}

// AutoSwitch reports whether one account is in the provider's auto-switch
// pool: true for a saved account that was not taken out, false for an
// account that is not saved or for a single-account provider.
func (s *Store) AutoSwitch(providerName, accountID string) bool {
	if !provider.CapabilitiesForProvider(providerName).SupportsMultipleAccounts() {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := s.state.Providers[providerName]
	return indexOfAccount(state.Accounts, accountID) >= 0 && !state.AutoSwitchOff[accountID]
}

// PoolAccount is the metadata auto-switch reads for one saved account.
type PoolAccount struct {
	ID                    string
	Email                 string
	DisplayName           string
	RefreshTokenExpiresAt int64
	AutoSwitch            bool
}

// PoolView is one provider's selection and pool, read in one critical
// section. Accounts are in card order.
type PoolView struct {
	ActiveAccountID string
	AutoSelected    bool
	Accounts        []PoolAccount
}

// Pool returns the provider's selection and pool flags from memory.
func (s *Store) Pool(providerName string) PoolView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := s.state.Providers[providerName]
	view := PoolView{
		ActiveAccountID: state.ActiveAccountID,
		AutoSelected:    state.AutoSelected,
		Accounts:        make([]PoolAccount, len(state.Accounts)),
	}
	for i, account := range state.Accounts {
		view.Accounts[i] = PoolAccount{
			ID:                    account.ID,
			Email:                 account.Email,
			DisplayName:           account.DisplayName,
			RefreshTokenExpiresAt: account.RefreshTokenExpiresAt,
			AutoSwitch:            !state.AutoSwitchOff[account.ID],
		}
	}
	return view
}

// RememberClaudeCatalog records the model answer one Claude probe reported for
// an account, together with the identity of the binary that reported it. The
// provider is always Claude: no other provider has a probe-enriched catalog.
//
// An empty account id and an account this store does not know are both
// no-ops — a probe can land after a removal, and there is then nothing to
// remember.
func (s *Store) RememberClaudeCatalog(accountID string, record ClaudeCatalogRecord) error {
	if accountID == "" {
		return nil
	}
	providerName := string(provider.Claude)
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	if indexOfAccount(previous.Accounts, accountID) < 0 {
		return nil
	}
	state := cloneProviderState(previous)
	if state.ClaudeCatalogs == nil {
		state.ClaudeCatalogs = make(map[string]ClaudeCatalogRecord, 1)
	}
	state.ClaudeCatalogs[accountID] = cloneClaudeCatalogRecord(record)
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return err
	}
	return nil
}

// ClaudeCatalog returns the model answer saved for one Claude account, as an
// independent copy. Absent for an account that has never probed, or whose
// record was dropped with it.
func (s *Store) ClaudeCatalog(accountID string) (ClaudeCatalogRecord, bool) {
	if accountID == "" {
		return ClaudeCatalogRecord{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.state.Providers[string(provider.Claude)].ClaudeCatalogs[accountID]
	if !ok {
		return ClaudeCatalogRecord{}, false
	}
	return cloneClaudeCatalogRecord(record), true
}

// ClaimProviderHome records userHome as the home this store runs against,
// once: the first claim is persisted and later claims change nothing. It is
// the only writer of the stamp, which earlier releases read (persistedState).
func (s *Store) ClaimProviderHome(userHome string) error {
	if strings.TrimSpace(userHome) == "" {
		return errors.New("provideraccounts: empty provider home claim")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.ProviderHome != "" {
		return nil
	}
	s.state.ProviderHome = filepath.Clean(userHome)
	if err := s.saveLocked(); err != nil {
		s.state.ProviderHome = ""
		return err
	}
	return nil
}

func (s *Store) saveLocked() error {
	if err := atomicfile.WriteJSON(s.path, s.state); err != nil {
		return fmt.Errorf("provideraccounts: save metadata: %w", err)
	}
	return nil
}

func validateAccount(account Account) error {
	if strings.TrimSpace(account.ID) == "" {
		return errors.New("provideraccounts: account id is required")
	}
	if strings.TrimSpace(account.Provider) == "" {
		return errors.New("provideraccounts: provider is required")
	}
	return nil
}

// mergeRefreshTokenExpiry keeps a saved OAuth-session deadline across writes
// that were never about it. Every identity writer builds its Account from a
// provider identity response, which carries no expiry at all, so taking the
// incoming zero literally would erase the field on each probe and re-add it on
// the next credential capture — a card that flickers between "login expires in
// 2 days" and silence. Zero means "not supplied here", and only
// NoteRefreshTokenExpiry, which has read the credential, may lower it.
func mergeRefreshTokenExpiry(incoming, existing Account) int64 {
	if incoming.RefreshTokenExpiresAt > 0 {
		return incoming.RefreshTokenExpiresAt
	}
	return existing.RefreshTokenExpiresAt
}

func indexOfAccount(accounts []Account, accountID string) int {
	for i := range accounts {
		if accounts[i].ID == accountID {
			return i
		}
	}
	return -1
}

func cloneAccounts(accounts []Account) []Account {
	out := make([]Account, len(accounts))
	for i := range accounts {
		out[i] = cloneAccount(accounts[i])
	}
	return out
}

func cloneProviderState(state ProviderState) ProviderState {
	state.Accounts = cloneAccounts(state.Accounts)
	state.ClaudeCatalogs = cloneClaudeCatalogs(state.ClaudeCatalogs)
	state.AutoSwitchOff = maps.Clone(state.AutoSwitchOff)
	state.PendingResets = clonePendingResets(state.PendingResets)
	state.ReservedSlots = maps.Clone(state.ReservedSlots)
	return state
}

func cloneClaudeCatalogs(catalogs map[string]ClaudeCatalogRecord) map[string]ClaudeCatalogRecord {
	if catalogs == nil {
		return nil
	}
	cloned := make(map[string]ClaudeCatalogRecord, len(catalogs))
	for id, record := range catalogs {
		cloned[id] = cloneClaudeCatalogRecord(record)
	}
	return cloned
}

func restoreProviderState(
	providers map[string]ProviderState,
	providerName string,
	previous ProviderState,
	existed bool,
) {
	if existed {
		providers[providerName] = previous
		return
	}
	delete(providers, providerName)
}

func cloneAccount(account Account) Account {
	account.OrgNameReported = false
	if account.RateLimits != nil {
		copy := cloneSnapshot(*account.RateLimits)
		account.RateLimits = &copy
	}
	account.UsageResets = cloneUsageResets(account.UsageResets)
	return account
}

func cloneClaudeCatalogRecord(record ClaudeCatalogRecord) ClaudeCatalogRecord {
	record.Wire = claude.CloneWireModels(record.Wire)
	record.Learned = provider.CloneModels(record.Learned)
	return record
}

func cloneSnapshot(snapshot provider.RateLimitsSnapshot) provider.RateLimitsSnapshot {
	snapshot.Limits = append([]provider.RateLimitEntry(nil), snapshot.Limits...)
	return snapshot
}

func resetExpiredLimits(snapshot *provider.RateLimitsSnapshot, now time.Time) *provider.RateLimitsSnapshot {
	if snapshot == nil {
		return nil
	}
	copy := cloneSnapshot(*snapshot)
	nowUnix := now.Unix()
	for i := range copy.Limits {
		entry := &copy.Limits[i]
		if entry.ResetsAt <= 0 || entry.ResetsAt > nowUnix {
			continue
		}
		// The next window starts at the account's first request after the
		// reset, so its boundary is unknown until a reading reports it. A
		// projected `old + k*window` is wrong in both directions: earlier when
		// usage resumed late, later when windows lapsed unused, and a later
		// one makes the merge reject partial readings against it.
		entry.UsedPercent = 0
		entry.ResetsAt = 0
	}
	return &copy
}

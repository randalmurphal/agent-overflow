package provideraccounts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/filelock"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/secret"
)

const (
	accountDirectoryName = "agent-overflow-accounts"
	maxCredentialBytes   = 16 << 20
)

var safeAccountID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ErrSingleAccountProvider reports an attempt to write credential slots, swap
// native credentials, or stage ephemeral homes for a provider whose native
// login AO observes read-only in single-account mode (for example, agy).
var ErrSingleAccountProvider = errors.New("provideraccounts: provider does not support saved credential slots")

func supportsMultiAccountSlots(providerName string) bool {
	return provider.CapabilitiesForProvider(providerName).SupportsMultipleAccounts()
}

// ErrSignedOutCredential reports a refusal to store the provider's own
// sign-out marker as if it were a credential. A husk is what the provider
// writes when it gives up on a token chain, so persisting one destroys
// whatever the destination held and leaves an account that looks logged in
// until the next request fails. The refusal lives in the write layer, not in
// caller discipline: every path that could reach a husk (a probe read-back, a
// rollback restore, a switch, an ephemeral seed) would otherwise need its own
// guard, and one forgotten guard is one unrecoverable login.
var ErrSignedOutCredential = errors.New("provideraccounts: credential is a provider sign-out, not a login")

type ProviderPaths struct {
	SharedHome     string
	CredentialFile string
	GlobalConfig   string
}

// SignedOutDetector reports that provider-authored credential bytes are the
// provider's own post-refresh-failure sign-out marker (for Claude, the
// blanked husk >= 2.1.219 writes on invalid_grant) rather than a usable
// credential. A true verdict refuses every durable write of those bytes and
// surfaces the account as needing login, so the predicate must never misfire
// on a real credential: a false positive drops a rotation at the write
// layer, which is itself a bricked login.
type SignedOutDetector func(providerName string, data []byte) bool

// ChainPosition reports where provider-authored credential bytes sit in one
// account's rotation chain, as a value that only increases as the chain
// advances (for Claude, the OAuth access token's expiry: fixed TTL, refreshed
// only near expiry, so every mint lands strictly further out). ok=false means
// these bytes carry no ordering signal, which permits any write.
//
// It exists so a saved slot being moved BACKWARDS onto a credential the
// provider has already superseded is VISIBLE. Rotating chains are single-use:
// an earlier position is not a stale copy that self-heals, it is a token the
// server has permanently retired, so the write that installs one is the last
// diagnosable moment before the account dies.
type ChainPosition func(providerName string, data []byte) (int64, bool)

// LoginExpiry reports when the provider's own OAuth session for these
// credential bytes ends, in epoch milliseconds: for Claude, the refresh
// token's `refreshTokenExpiresAt`. ok=false means the bytes name no deadline,
// which is UNKNOWN and never "expired".
//
// Past that moment the credential is not yet a husk: the file still holds
// tokens and the provider still reports them, right up until something
// attempts the refresh that turns it into one. So unlike SignedOutDetector
// this gates USE, not writes: what may be activated, probed, or refreshed.
// Expired bytes must still be preserved into their slot and rolled back
// correctly, because destroying an account's last credential over a condition
// a sign-in repairs is the worse failure.
type LoginExpiry func(providerName string, data []byte) (int64, bool)

// TokenFingerprint identifies the refresh token provider-native credential
// bytes hold, as a hex SHA-256: equal across rewrites that keep the token,
// different once a rotation replaces it. ok=false means the bytes hold no
// refresh token, so nothing in them can be consumed.
type TokenFingerprint func(providerName string, data []byte) (string, bool)

// Policy carries the provider-specific credential predicates this package
// cannot implement itself without importing a provider package. They are
// supplied at construction rather than through setters, so a store that
// silently accepts production-refused bytes cannot be built by forgetting a
// wiring call: the zero value is that choice made explicit, acceptable only
// for focused tests exercising something other than these rules.
type Policy struct {
	SignedOut      SignedOutDetector
	ChainPosition  ChainPosition
	LoginExpiresAt LoginExpiry
	// TokenFingerprint names what a crash recovery records as consumed
	// (consumed.go). Without it nothing is recorded.
	TokenFingerprint TokenFingerprint
}

// Credentials owns Agent Overflow's opaque copies of provider-native
// credentials. Provider processes always run against SharedHome; saved account
// directories receive only the provider's credential file from Agent Overflow
// (or, on macOS for Claude, identify a config-scoped native Keychain entry).
// Unrecognized contents in registered directories are ignored.
type Credentials struct {
	userHome    string
	keychain    providerKeychain
	agyKeychain providerKeychain
	// policy holds the provider-specific predicates this store was
	// constructed with. The app wires them so this package need not import a
	// provider package; activation, slot writes, and ephemeral seeding all
	// consult them through credentialSignedOut and supersededSlotWrite.
	policy Policy
	// beforeEphemeralClaimForTest, when a test sets it, runs between a
	// sweep's read of the entry at entryPath and its claim of the entry's
	// lease.
	beforeEphemeralClaimForTest func(entryPath string)
}

// CredentialSnapshot is one stable read from a provider-native credential
// store. The bytes remain opaque to Agent Overflow and print as
// secret.Redacted wherever a snapshot is formatted, logged or encoded;
// Bytes is the only way to read them.
type CredentialSnapshot struct {
	data *secret.Bytes
}

// NewCredentialSnapshot takes ownership of data.
func NewCredentialSnapshot(data []byte) CredentialSnapshot {
	return CredentialSnapshot{data: secret.Adopt(data)}
}

// Bytes returns the credential. The slice aliases the snapshot; callers
// must not modify it.
func (s CredentialSnapshot) Bytes() []byte { return s.data.Reveal() }

func (CredentialSnapshot) String() string   { return secret.Redacted }
func (CredentialSnapshot) GoString() string { return secret.Redacted }

// Format prints secret.Redacted for every verb and flag.
func (CredentialSnapshot) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(secret.Redacted)) }

func (CredentialSnapshot) MarshalJSON() ([]byte, error) {
	return []byte(`"` + secret.Redacted + `"`), nil
}
func (CredentialSnapshot) MarshalText() ([]byte, error) { return []byte(secret.Redacted), nil }
func (CredentialSnapshot) LogValue() slog.Value         { return slog.StringValue(secret.Redacted) }

// NewCredentials builds the credential store. See Policy for why the
// provider-specific predicates are constructor arguments rather than setters.
func NewCredentials(userHome string, policy Policy) (*Credentials, error) {
	if strings.TrimSpace(userHome) == "" {
		return nil, errors.New("provideraccounts: empty user home")
	}
	return &Credentials{
		userHome:    filepath.Clean(userHome),
		keychain:    defaultClaudeKeychain(),
		agyKeychain: defaultAgyKeychain(),
		policy:      policy,
	}, nil
}

// NewCredentialsWithFileKeychain builds Credentials whose darwin Keychain
// backends are file-backed stand-ins instead of security(1).
// The agent harness needs this: it boots the real app binary
// (testing.Testing() is false) against a redirected $HOME, which
// isolates every file store but NOT the Keychain; active slots'
// service names ignore the home entirely, so a security(1)-backed
// harness run would read and write the developer's real logins.
// Harness runs use mock providers only, so no real credential
// is ever needed.
func NewCredentialsWithFileKeychain(userHome string, policy Policy) (*Credentials, error) {
	credentials, err := NewCredentials(userHome, policy)
	if err != nil {
		return nil, err
	}
	credentials.keychain = fileClaudeKeychain{}
	credentials.agyKeychain = fileAgyKeychain{}
	return credentials, nil
}

// AgyCanonicalFileStorage reports whether the canonical Antigravity login
// this store reads and writes is the file under the canonical home (true) or
// the macOS Keychain item (false). An agy process launched for the canonical
// login must use the same store (agy.CanonicalHome); a failed Keychain query
// is returned, never answered as either store.
func (c *Credentials) AgyCanonicalFileStorage(ctx context.Context) (bool, error) {
	keychain, ok := c.keychainFor("agy")
	if !ok {
		return true, nil
	}
	switch backend := keychain.(type) {
	case fileAgyKeychain:
		return true, nil
	case securityAgyKeychain:
		paths, err := c.Paths("agy")
		if err != nil {
			return false, err
		}
		fileStorage, err := backend.canonicalFileStorage(ctx, paths.SharedHome, agyKeychainQueryTimeout)
		if err != nil {
			return false, fmt.Errorf("provideraccounts: query the macOS Keychain for the Antigravity login: %w", err)
		}
		return fileStorage, nil
	default:
		return false, fmt.Errorf("provideraccounts: unknown Antigravity credential backend %T", keychain)
	}
}

func (c *Credentials) keychainFor(providerName string) (providerKeychain, bool) {
	if runtime.GOOS != "darwin" {
		return nil, false
	}
	switch providerName {
	case "claude":
		return c.keychain, true
	case "agy":
		return c.agyKeychain, true
	default:
		return nil, false
	}
}

func (c *Credentials) credentialSignedOut(providerName string, data []byte) bool {
	return c.policy.SignedOut != nil && c.policy.SignedOut(providerName, data)
}

// CredentialSignedOut reports that these bytes are the provider's own
// sign-out marker rather than a login, for callers that must answer the
// question before they have anywhere to write. No detector installed means
// no provider claims a sign-out shape, which answers false.
func (c *Credentials) CredentialSignedOut(providerName string, data []byte) bool {
	return c.credentialSignedOut(providerName, data)
}

// CredentialLoginExpiresAt reports when the login these bytes hold stops
// working, in epoch milliseconds. 0 means the bytes name no deadline. No
// predicate installed answers 0 for everything, so a store built without one
// simply never sees a session end.
func (c *Credentials) CredentialLoginExpiresAt(providerName string, data []byte) int64 {
	if c.policy.LoginExpiresAt == nil {
		return 0
	}
	expiresAt, ok := c.policy.LoginExpiresAt(providerName, data)
	if !ok || expiresAt <= 0 {
		return 0
	}
	return expiresAt
}

// CredentialLoginExpired reports that these bytes hold a login that has stopped
// working: its session deadline has passed and the provider would have to
// renew the access token, which would only convert the bytes into the
// provider's sign-out husk. The boundary belongs to the expired side.
func (c *Credentials) CredentialLoginExpired(providerName string, data []byte, now time.Time) bool {
	expiresAt := c.CredentialLoginExpiresAt(providerName, data)
	return expiresAt > 0 && expiresAt <= now.UnixMilli()
}

func (c *Credentials) Paths(providerName string) (ProviderPaths, error) {
	switch providerName {
	case "claude":
		return ProviderPaths{
			SharedHome:     filepath.Join(c.userHome, ".claude"),
			CredentialFile: claudeCredentialFileName,
			GlobalConfig:   filepath.Join(c.userHome, ".claude.json"),
		}, nil
	case "codex":
		return ProviderPaths{
			SharedHome:     filepath.Join(c.userHome, ".codex"),
			CredentialFile: "auth.json",
		}, nil
	case "agy":
		return ProviderPaths{
			SharedHome:     filepath.Join(c.userHome, ".gemini", "antigravity-cli"),
			CredentialFile: "antigravity-oauth-token",
		}, nil
	default:
		return ProviderPaths{}, fmt.Errorf("provideraccounts: unsupported provider %q", providerName)
	}
}

func (c *Credentials) ActiveCredentialPath(providerName string) (string, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return "", err
	}
	return filepath.Join(paths.SharedHome, paths.CredentialFile), nil
}

func (c *Credentials) AccountCredentialPath(providerName, accountID string) (string, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return "", err
	}
	accountDir, err := c.accountDirectory(providerName, accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(accountDir, paths.CredentialFile), nil
}

func (c *Credentials) accountDirectory(providerName, accountID string) (string, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return "", err
	}
	if !safeAccountID.MatchString(accountID) {
		return "", fmt.Errorf("provideraccounts: invalid account id %q", accountID)
	}
	root := filepath.Join(paths.SharedHome, accountDirectoryName)
	if err := validateDirectoryIfPresent(root, "managed account root"); err != nil {
		return "", err
	}
	accountDir := filepath.Join(root, accountID)
	if err := validateDirectoryIfPresent(accountDir, "managed account directory"); err != nil {
		return "", err
	}
	return accountDir, nil
}

func validateDirectoryIfPresent(path, label string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("provideraccounts: inspect %s: %w", label, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("provideraccounts: %s %s is not a directory", label, path)
	}
	return nil
}

func (c *Credentials) ensureAccountDirectory(providerName, accountID string) (string, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return "", err
	}
	accountDir, err := c.accountDirectory(providerName, accountID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(paths.SharedHome, 0o700); err != nil {
		return "", fmt.Errorf("provideraccounts: create %s home: %w", providerName, err)
	}
	if err := os.Chmod(paths.SharedHome, 0o700); err != nil {
		return "", fmt.Errorf("provideraccounts: secure %s home: %w", providerName, err)
	}
	root := filepath.Dir(accountDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("provideraccounts: create managed account root: %w", err)
	}
	if err := validateDirectoryIfPresent(root, "managed account root"); err != nil {
		return "", err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return "", fmt.Errorf("provideraccounts: secure managed account root: %w", err)
	}
	if err := os.MkdirAll(accountDir, 0o700); err != nil {
		return "", fmt.Errorf("provideraccounts: create managed account directory: %w", err)
	}
	if err := validateDirectoryIfPresent(accountDir, "managed account directory"); err != nil {
		return "", err
	}
	if err := os.Chmod(accountDir, 0o700); err != nil {
		return "", fmt.Errorf("provideraccounts: secure managed account directory: %w", err)
	}
	return accountDir, nil
}

// CredentialPresent reports whether the credential this account would be
// activated from is readable: the canonical native store when active is
// true, that account's saved slot otherwise.
//
// Metadata can outlive its credential: an interrupted registration, a
// slot lost to an older storage layout, a file removed by hand. Such an
// account can never be selected, so callers surface it as needing a
// fresh login rather than letting a switch fail with a raw filesystem
// error. Unreadable counts as absent: for this question a corrupt or
// non-regular credential is no more usable than a missing one. ctx ends a
// Keychain presence query.
func (c *Credentials) CredentialPresent(ctx context.Context, providerName, accountID string, active bool) (bool, error) {
	home, err := c.credentialLocation(providerName, accountID, active)
	if err != nil {
		return false, err
	}
	paths, err := c.Paths(providerName)
	if err != nil {
		return false, err
	}
	if kc, ok := c.keychainFor(providerName); ok {
		return kc.present(ctx, home, active)
	}
	info, statErr := os.Lstat(filepath.Join(home, paths.CredentialFile))
	if statErr != nil {
		return false, nil
	}
	return info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() > 0, nil
}

// CredentialState is everything ONE read of an account's credential can tell a
// listing: whether the account could be activated right now, and when its
// login stops being renewable.
//
// They travel together because they come from the same bytes and the listing
// needs both: and on macOS each credential access is a security(1)
// subprocess, so asking twice would double the cost of opening the account
// picker for no extra information.
type CredentialState struct {
	// Usable reports that the credential is present, is not the provider's
	// sign-out husk, and holds a login whose OAuth session has not ended. All
	// three are the same state to the user: sign in again.
	Usable bool
	// SignedOut reports that the credential holds the provider's own sign-out
	// husk rather than being missing from disk or Keychain.
	SignedOut bool
	// LoginExpiresAt is when that login stops working, in epoch milliseconds,
	// or 0 when the bytes name no deadline. It is reported whether or
	// not the account is usable: an expired account's card exists to say WHEN
	// it expired.
	LoginExpiresAt int64
}

// InspectCredential answers CredentialState for one account: the canonical
// native store when active is true, that account's saved slot otherwise.
//
// A missing credential answers "unusable" with no error; a read that fails for
// any other reason propagates, so a caller can tell "definitely unusable" from
// "could not find out".
func (c *Credentials) InspectCredential(
	providerName, accountID string,
	active bool,
) (CredentialState, error) {
	snapshot, err := c.ReadCredentialSnapshot(providerName, accountID, active)
	if IsCredentialMissing(err) {
		return CredentialState{}, nil
	}
	if err != nil {
		return CredentialState{}, err
	}
	if len(snapshot.Bytes()) == 0 {
		return CredentialState{}, nil
	}
	if c.credentialSignedOut(providerName, snapshot.Bytes()) {
		return CredentialState{SignedOut: true}, nil
	}
	state := CredentialState{
		LoginExpiresAt: c.CredentialLoginExpiresAt(providerName, snapshot.Bytes()),
	}
	state.Usable = !c.CredentialLoginExpired(providerName, snapshot.Bytes(), time.Now())
	return state, nil
}

// CredentialUsable is InspectCredential for callers that only need the
// verdict. Callers surfacing "needs login" must ask this rather than
// CredentialPresent, which only sees the file.
func (c *Credentials) CredentialUsable(providerName, accountID string, active bool) (bool, error) {
	state, err := c.InspectCredential(providerName, accountID, active)
	return state.Usable, err
}

// ReadCredential returns opaque bytes from the canonical native store when
// active is true, or from one saved account slot otherwise.
func (c *Credentials) ReadCredential(providerName, accountID string, active bool) ([]byte, error) {
	snapshot, err := c.ReadCredentialSnapshot(providerName, accountID, active)
	return snapshot.Bytes(), err
}

func (c *Credentials) ReadCredentialSnapshot(
	providerName string,
	accountID string,
	active bool,
) (CredentialSnapshot, error) {
	home, err := c.credentialLocation(providerName, accountID, active)
	if err != nil {
		return CredentialSnapshot{}, err
	}
	snapshot, err := c.readCredentialAt(providerName, home, active)
	// Older AO versions saved only the primary Keychain item. Treat a
	// definitively missing companion as a missing login in a saved slot
	// only. Native, dedicated and temporary homes must still fail closed.
	if !active && errors.Is(err, errMissingClaudeCompanion) {
		return CredentialSnapshot{}, ErrCredentialMissing
	}
	return snapshot, err
}

// ReadCredentialAtHome reads the credential a provider process would
// authenticate with when its config home is pinned to home: the ephemeral
// homes used for logins and for probing a saved account.
//
// Read-only, and it is the read half of the rotation watch: a probe has to be
// able to see the credential of whatever home it pinned, or it cannot tell
// whether the CLI's own token rotation reached disk before teardown.
func (c *Credentials) ReadCredentialAtHome(providerName, home string) (CredentialSnapshot, error) {
	return c.readCredentialAt(providerName, home, false)
}

func (c *Credentials) readCredentialAt(
	providerName string,
	home string,
	active bool,
) (CredentialSnapshot, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return CredentialSnapshot{}, err
	}
	if kc, ok := c.keychainFor(providerName); ok {
		data, err := kc.read(home, active)
		return NewCredentialSnapshot(data), err
	}
	return readCredentialSnapshot(filepath.Join(home, paths.CredentialFile))
}

func (c *Credentials) credentialLocation(
	providerName string,
	accountID string,
	active bool,
) (string, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return "", err
	}
	home := paths.SharedHome
	if !active {
		home, err = c.accountDirectory(providerName, accountID)
		if err != nil {
			return "", err
		}
	}
	return home, nil
}

// writeCredentialAt is the ONE place opaque credential bytes become durable,
// and therefore the one place the sign-out refusal lives: and the one place
// that can see a slot being moved backwards along its rotation chain.
func (c *Credentials) writeCredentialAt(
	providerName string,
	home string,
	active bool,
	data []byte,
) error {
	if c.credentialSignedOut(providerName, data) {
		return fmt.Errorf("%w (%s)", ErrSignedOutCredential, providerName)
	}
	// Slot homes only. A slot holds one account for its whole life, so
	// "backwards" is meaningful there; the canonical home legitimately moves
	// between accounts on every switch, where an earlier expiry says nothing.
	if !active {
		c.noteSupersededSlotWrite(providerName, home, data)
	}
	return c.storeCredentialAt(providerName, home, active, data)
}

// noteSupersededSlotWrite records that home already holds a credential from
// FURTHER ALONG this account's rotation chain than data: a caller that
// believed it held newer bytes than it did, which is either a rotation being
// resurrected or a credential landing in the wrong slot.
//
// It OBSERVES; it does not refuse. Refusing was tried and is worse than the
// disease. A slot is only ever written from a path that has just read the
// live credential, so a genuine resurrection has no remaining source once
// rollback stopped rewinding bytes (see rollback.go): while a wrong verdict
// here is unrecoverable in both directions. It would drop a real rotation,
// and because the refusal cannot lower a slot's position either, one bad
// value (a credential minted under a skewed clock, a foreign shape with a
// different lifetime) would wedge that slot permanently, with the callers
// that re-read the slot afterwards silently activating the stale bytes it is
// now stuck on.
//
// So the ordering signal earns its keep as evidence rather than as a gate:
// if a login dies again, this line names the write that did it.
func (c *Credentials) noteSupersededSlotWrite(providerName, home string, data []byte) {
	if c.policy.ChainPosition == nil {
		return
	}
	incoming, ok := c.policy.ChainPosition(providerName, data)
	if !ok {
		return
	}
	existing, err := c.readCredentialAt(providerName, home, false)
	if err != nil {
		return
	}
	current, ok := c.policy.ChainPosition(providerName, existing.Bytes())
	if !ok || incoming >= current {
		return
	}
	log.Printf(
		"provideraccounts: a %s credential write moved a saved slot BACKWARDS along its "+
			"rotation chain (incoming position %d, saved %d); if this account stops "+
			"working, this write is why",
		providerName,
		incoming,
		current,
	)
}

// storeCredentialAt performs the write itself. It is separate from
// writeCredentialAt for exactly one caller: the test helper that impersonates
// the provider CLI, which is the actor that legitimately writes a husk.
func (c *Credentials) storeCredentialAt(
	providerName string,
	home string,
	active bool,
	data []byte,
) error {
	if len(data) == 0 {
		return errors.New("provideraccounts: empty credential snapshot")
	}
	if len(data) > maxCredentialBytes {
		return errors.New("provideraccounts: credential snapshot exceeds the size limit")
	}
	paths, err := c.Paths(providerName)
	if err != nil {
		return err
	}
	if kc, ok := c.keychainFor(providerName); ok {
		return kc.write(home, active, data)
	}
	return atomicfile.Write(filepath.Join(home, paths.CredentialFile), data)
}

func (c *Credentials) writeAccountCredentialLocked(providerName, accountID string, data []byte) error {
	home, err := c.ensureAccountDirectory(providerName, accountID)
	if err != nil {
		return err
	}
	if consumed, err := c.consumedSlotWrite(providerName, accountID, data); err != nil || consumed {
		return err
	}
	return c.writeCredentialAt(providerName, home, false, data)
}

// accountLockDirectoryName holds one lock file per account slot, beside the
// slot directories rather than inside them: removal deletes a slot
// directory while holding its lock, and the lock file outlives the
// directory so every contender keeps opening the same inode.
const accountLockDirectoryName = "agent-overflow-account-locks"

// slotLockWait bounds the wait for another process's slot write or
// removal, which is one small file operation.
const slotLockWait = 5 * time.Second

// lockSlot takes an account slot's lock. Every slot write and removal holds
// it, so a writer that reads the slot to decide what to write (the
// ephemeral sweep's adoption) can hold it across the read and the write
// against other processes sharing the provider home.
func (c *Credentials) lockSlot(providerName, accountID string) (*os.File, error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return nil, err
	}
	if !safeAccountID.MatchString(accountID) {
		return nil, fmt.Errorf("provideraccounts: invalid account id %q", accountID)
	}
	dir := filepath.Join(paths.SharedHome, accountLockDirectoryName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("provideraccounts: create account lock directory: %w", err)
	}
	// A process root: slot writes and removals are synchronous store calls
	// with no caller context (internal/app calls RemoveAccount), bounded here.
	ctx, cancel := context.WithTimeout(context.Background(), slotLockWait)
	defer cancel()
	lock, err := filelock.Acquire(ctx, filepath.Join(dir, accountID+".lock"))
	if err != nil {
		return nil, fmt.Errorf("provideraccounts: lock %s account slot %s: %w", providerName, accountID, err)
	}
	return lock, nil
}

func releaseSlot(lock *os.File) error {
	if err := filelock.Release(lock); err != nil {
		return fmt.Errorf("provideraccounts: release account slot lock: %w", err)
	}
	return nil
}

// chainAdvances reports that next sits strictly later than current on one
// account's rotation chain. Bytes without an ordering signal never
// advance anything.
func (c *Credentials) chainAdvances(providerName string, current, next []byte) bool {
	if c.policy.ChainPosition == nil {
		return false
	}
	currentPosition, ok := c.policy.ChainPosition(providerName, current)
	if !ok {
		return false
	}
	nextPosition, ok := c.policy.ChainPosition(providerName, next)
	return ok && nextPosition > currentPosition
}

// ReplaceAccountCredential writes data into a slot only while the slot still
// holds expected, the credential data was derived from. It reports whether
// the slot holds data afterwards; false means the slot moved on (a sign-in,
// a recovery, a removal) and was left as it stands. A write whose own
// earlier attempt already landed reports true without writing again.
//
// A writer holding bytes it read earlier uses this instead of
// WriteAccountCredential: by the time it writes, another process may have
// put a later credential there, and an unconditional write would rewind
// the slot onto a refresh token that has already been used.
//
// A slot that holds expected but sits strictly later on the rotation chain
// than data is kept too, whatever login either holds. Another store's boot
// sweep can leave a slot there, ahead of the canonical credential a
// selected probe derives data from, and bytes behind a rotation hold the
// refresh token it consumed. When data is instead a different live login,
// keeping the slot loses nothing either. Unlike the unconditional writes
// noteSupersededSlotWrite only observes, this refusal cannot wedge a slot:
// sign-ins and switches still write it.
func (c *Credentials) ReplaceAccountCredential(providerName, accountID string, expected, data []byte) (replaced bool, retErr error) {
	if !supportsMultiAccountSlots(providerName) {
		return false, fmt.Errorf("%w (%s)", ErrSingleAccountProvider, providerName)
	}
	accountDir, err := c.accountDirectory(providerName, accountID)
	if err != nil {
		return false, err
	}
	lock, err := c.lockSlot(providerName, accountID)
	if err != nil {
		return false, err
	}
	defer func() { retErr = errors.Join(retErr, releaseSlot(lock)) }()
	current, err := c.readCredentialAt(providerName, accountDir, false)
	switch {
	case IsCredentialMissing(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("provideraccounts: inspect %s slot %s before replacing it: %w", providerName, accountID, err)
	case bytes.Equal(current.Bytes(), data):
		return true, nil
	case !bytes.Equal(current.Bytes(), expected):
		return false, nil
	case c.chainAdvances(providerName, data, current.Bytes()):
		return false, nil
	}
	if consumed, err := c.consumedSlotWrite(providerName, accountID, data); err != nil || consumed {
		return false, err
	}
	if err := c.writeCredentialAt(providerName, accountDir, false, data); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Credentials) WriteAccountCredential(providerName, accountID string, data []byte) error {
	if !supportsMultiAccountSlots(providerName) {
		return fmt.Errorf("%w (%s)", ErrSingleAccountProvider, providerName)
	}
	lock, err := c.lockSlot(providerName, accountID)
	if err != nil {
		return err
	}
	writeErr := c.writeAccountCredentialLocked(providerName, accountID, data)
	return errors.Join(writeErr, releaseSlot(lock))
}

func (c *Credentials) writeActiveCredential(providerName string, data []byte) error {
	if !supportsMultiAccountSlots(providerName) {
		return fmt.Errorf("%w (%s)", ErrSingleAccountProvider, providerName)
	}
	if c.credentialSignedOut(providerName, data) {
		return fmt.Errorf("%w (%s)", ErrSignedOutCredential, providerName)
	}
	return c.storeActiveCredential(providerName, data)
}

// storeActiveCredential is writeActiveCredential without the sign-out refusal,
// for the provider-impersonating test helper only.
func (c *Credentials) storeActiveCredential(providerName string, data []byte) error {
	paths, err := c.Paths(providerName)
	if err != nil {
		return err
	}
	release, err := c.lockCredentialWrite(providerName, paths.SharedHome)
	if err != nil {
		return err
	}
	defer release()
	return c.storeActiveCredentialLocked(providerName, paths, data)
}

// replaceActiveCredentialHolding writes data as the canonical credential only
// while the canonical credential still holds the refresh token token
// fingerprints, and reports whether it wrote. The check and the write are
// one operation under the provider's credential-write locks: for Claude the
// CLI's own, so a sign-in or a refresh lands wholly before the check or after
// the write. Codex takes no lock AO can share, so a native Codex writer
// cannot be excluded: its check and write run back to back, and a sign-in
// that completes between them is replaced.
func (c *Credentials) replaceActiveCredentialHolding(providerName, token string, data []byte) (bool, error) {
	if c.credentialSignedOut(providerName, data) {
		return false, fmt.Errorf("%w (%s)", ErrSignedOutCredential, providerName)
	}
	paths, err := c.Paths(providerName)
	if err != nil {
		return false, err
	}
	release, err := c.lockCredentialWrite(providerName, paths.SharedHome)
	if err != nil {
		return false, err
	}
	defer release()
	current, err := c.readCredentialAt(providerName, paths.SharedHome, true)
	if IsCredentialMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("provideraccounts: inspect canonical %s credential: %w", providerName, err)
	}
	if !c.holdsConsumed(providerName, current.Bytes(), token) {
		return false, nil
	}
	if err := c.storeActiveCredentialLocked(providerName, paths, data); err != nil {
		return false, err
	}
	return true, nil
}

// storeActiveCredentialLocked is the canonical write itself, for a caller
// holding the provider's credential-write locks.
func (c *Credentials) storeActiveCredentialLocked(providerName string, paths ProviderPaths, data []byte) error {
	if _, ok := c.keychainFor(providerName); !ok {
		activePath := filepath.Join(paths.SharedHome, paths.CredentialFile)
		if info, statErr := os.Lstat(activePath); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("provideraccounts: active credential path %s must not be a symlink", activePath)
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("provideraccounts: inspect active credential path: %w", statErr)
		}
	}
	return c.storeCredentialAt(providerName, paths.SharedHome, true, data)
}

func readCredentialSnapshot(path string) (CredentialSnapshot, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return CredentialSnapshot{}, err
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() {
		return CredentialSnapshot{}, fmt.Errorf("%s is not a regular credential file", path)
	}
	if pathInfo.Size() > maxCredentialBytes {
		return CredentialSnapshot{}, fmt.Errorf("%s exceeds the credential size limit", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return CredentialSnapshot{}, err
	}
	defer func() { _ = file.Close() }()
	openedInfo, err := file.Stat()
	if err != nil {
		return CredentialSnapshot{}, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(pathInfo, openedInfo) {
		return CredentialSnapshot{}, fmt.Errorf("%s changed while opening credential file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil {
		return CredentialSnapshot{}, err
	}
	if len(data) > maxCredentialBytes {
		return CredentialSnapshot{}, fmt.Errorf("%s exceeds the credential size limit", path)
	}
	if len(data) == 0 {
		return CredentialSnapshot{}, fmt.Errorf("%s is empty", path)
	}
	currentInfo, err := os.Lstat(path)
	if err != nil {
		return CredentialSnapshot{}, err
	}
	if currentInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, currentInfo) {
		return CredentialSnapshot{}, fmt.Errorf("%s changed while reading credential file", path)
	}
	return NewCredentialSnapshot(data), nil
}

func IsCredentialMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrCredentialMissing)
}

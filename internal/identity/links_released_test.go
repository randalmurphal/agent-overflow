package identity

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/owndevices"
	"agent-overflow/internal/store"
)

// A paired computer's owned spawn is linked to its thread here through the
// device that made it, and a session end that leaves that device no way in
// releases the link in its own write (store.endSessionsTx). Every such end
// hands the released threads to one function (OnLinksReleased), so the app
// can give them their sidebar rows; none drops them.

// linkThread makes a thread here that a spawn from device links, and
// returns its id.
func linkThread(t *testing.T, st *store.Store, deviceID string) string {
	t.Helper()
	id := uuid.NewString()
	if err := st.CreateThread(store.Thread{ID: id, Title: "worker", Provider: "claude", WorkspacePath: t.TempDir(), CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	token := uuid.NewString()
	if _, _, err := st.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: token, OwnerDeviceID: deviceID, SourceComputerID: "desk", SourceThreadID: "lead",
		Kind: store.ThreadRequestSpawn, SpawnLink: true, CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if named, _, err := st.SetThreadReceiptTarget(token, id, true); err != nil || !named {
		t.Fatalf("name the linked thread: %v, %v", named, err)
	}
	receipt, found, err := st.GetThreadRequestReceipt(token)
	if err != nil || !found || !receipt.SpawnLink {
		t.Fatalf("the link from %s was not written: %+v, %v, %v", deviceID, receipt, found, err)
	}
	return id
}

// recordReleases installs a hook that keeps every released thread.
func recordReleases(s *Sessions) func() []string {
	var mu sync.Mutex
	var released []string
	s.OnLinksReleased(func(threadIDs []string) {
		mu.Lock()
		defer mu.Unlock()
		released = append(released, threadIDs...)
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(released)
	}
}

func TestEverySessionEndThatReleasesALinkHandsItOver(t *testing.T) {
	t.Run("revoking the device's last session", func(t *testing.T) {
		s, st, _, owner, device := newFixture(t)
		released := recordReleases(s)
		first, _ := mustMint(t, s, owner, device, time.Hour)
		second, _ := mustMint(t, s, owner, device, time.Hour)
		worker := linkThread(t, st, device.ID)
		if _, err := s.RevokeSession(first.ID); err != nil {
			t.Fatal(err)
		}
		if got := released(); len(got) != 0 {
			t.Fatalf("revoking one of two sessions released %v", got)
		}
		if _, err := s.RevokeSession(second.ID); err != nil {
			t.Fatal(err)
		}
		if got := released(); !slices.Equal(got, []string{worker}) {
			t.Fatalf("revoking the last session released %v, want %s", got, worker)
		}
	})
	t.Run("revoking the device", func(t *testing.T) {
		s, st, _, owner, device := newFixture(t)
		released := recordReleases(s)
		mustMint(t, s, owner, device, time.Hour)
		worker := linkThread(t, st, device.ID)
		if _, err := s.RevokeDevice(device.ID); err != nil {
			t.Fatal(err)
		}
		if got := released(); !slices.Equal(got, []string{worker}) {
			t.Fatalf("revoking the device released %v, want %s", got, worker)
		}
	})
	t.Run("pruning an expired session", func(t *testing.T) {
		s, st, c, owner, device := newFixture(t)
		released := recordReleases(s)
		mustMint(t, s, owner, device, time.Hour)
		worker := linkThread(t, st, device.ID)
		// Past the session's refresh window too: until then it can still renew.
		c.at = c.at.Add(RenewablePolicyForDevice(device).Refresh + 48*time.Hour)
		s.PruneCredentials(time.Hour)
		if got := released(); !slices.Equal(got, []string{worker}) {
			t.Fatalf("pruning the expired session released %v, want %s", got, worker)
		}
	})
	t.Run("a merge removing a member", func(t *testing.T) {
		s, st, _, owner, _ := newFixture(t)
		released := recordReleases(s)
		member := newSigningDevice(t)
		paired := personalPair(t, s, owner, member)
		session, err := st.GetSession(paired.Tokens.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		worker := linkThread(t, st, session.DeviceID)
		row, err := st.OwnDevice(member.thumbprint())
		if err != nil {
			t.Fatal(err)
		}
		row.Removed = true
		if _, err := s.MergeOwnDevices([]owndevices.Member{row}); err != nil {
			t.Fatal(err)
		}
		if got := released(); !slices.Equal(got, []string{worker}) {
			t.Fatalf("removing the member released %v, want %s", got, worker)
		}
	})
}

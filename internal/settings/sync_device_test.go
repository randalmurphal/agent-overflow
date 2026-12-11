package settings

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSyncDeviceAppliesValidKeysAndSkipsUnknownAndInvalid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	svc := NewService(dir)
	store := newFakeTierStore()
	svc.AttachTierStore(store, "client:backend")

	caller := svc.For("device:phone-1", DevicePhone)
	result, err := caller.SyncDevice(map[string]any{
		"notificationsEnabled": false,
		"notifyQuietWhen":      "futureModeNotYetKnown",
		"notifyError":          "not-a-bool",
		"someFutureSetting":    true,
		"claudeBinaryPath":     "/tmp/evil",
		"backgroundGitFetch":   false,
		"notifyTurnComplete":   false,
	})
	if err != nil {
		t.Fatalf("SyncDevice: %v", err)
	}

	wantSkipped := []SkippedDeviceSetting{
		{Key: "backgroundGitFetch", Reason: SkipReasonUnknown},
		{Key: "claudeBinaryPath", Reason: SkipReasonUnknown},
		{Key: "notifyError", Reason: SkipReasonInvalid},
		{Key: "notifyQuietWhen", Reason: SkipReasonInvalid},
		{Key: "someFutureSetting", Reason: SkipReasonUnknown},
	}
	if !slices.Equal(result.Skipped, wantSkipped) {
		t.Fatalf("skipped = %+v, want %+v", result.Skipped, wantSkipped)
	}

	got := caller.Get()
	if got.NotificationsEnabled {
		t.Error("notificationsEnabled was not applied")
	}
	if got.NotifyTurnComplete {
		t.Error("notifyTurnComplete was not applied")
	}
	if got.NotifyQuietWhen != DefaultSettings.NotifyQuietWhen {
		t.Errorf("notifyQuietWhen = %q, want default %q", got.NotifyQuietWhen, DefaultSettings.NotifyQuietWhen)
	}
	if got.ClaudeBinaryPath != DefaultSettings.ClaudeBinaryPath {
		t.Errorf("host key claudeBinaryPath was mutated: %q", got.ClaudeBinaryPath)
	}
	if got.BackgroundGitFetch != DefaultSettings.BackgroundGitFetch {
		t.Errorf("user key backgroundGitFetch was mutated: %v", got.BackgroundGitFetch)
	}
}

func TestSyncDeviceAllSkippedDoesNotWriteOrNotify(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	svc := NewService(dir)
	store := newFakeTierStore()
	svc.AttachTierStore(store, "client:backend")

	notified := 0
	svc.SetChangeObserver(func([]TierChange) { notified++ })

	caller := svc.For("device:phone-1", DevicePhone)
	result, err := caller.SyncDevice(map[string]any{
		"unknownKey":      1,
		"notifyQuietWhen": "bogusEnum",
	})
	if err != nil {
		t.Fatalf("SyncDevice: %v", err)
	}
	wantSkipped := []SkippedDeviceSetting{
		{Key: "notifyQuietWhen", Reason: SkipReasonInvalid},
		{Key: "unknownKey", Reason: SkipReasonUnknown},
	}
	if !slices.Equal(result.Skipped, wantSkipped) {
		t.Fatalf("skipped = %+v, want %+v", result.Skipped, wantSkipped)
	}
	if notified != 0 {
		t.Fatalf("observer fired %d times for all-skipped sync", notified)
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("settings.json should not be created on all-skipped sync (err=%v)", err)
	}
}

func TestSyncDeviceBatchFastPathAndNoOpDoesNotWriteOrNotify(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	svc := NewService(dir)
	store := newFakeTierStore()
	svc.AttachTierStore(store, "client:backend")

	notified := 0
	svc.SetChangeObserver(func([]TierChange) { notified++ })

	caller := svc.For("device:phone-1", DevicePhone)
	// First sync changes two keys through the batch fast path.
	res, err := caller.SyncDevice(map[string]any{
		"notificationsEnabled": false,
		"notifyTurnComplete":   false,
	})
	if err != nil {
		t.Fatalf("first SyncDevice: %v", err)
	}
	if len(res.Skipped) != 0 {
		t.Fatalf("skipped = %+v, want empty", res.Skipped)
	}
	if notified != 1 {
		t.Fatalf("observer fired %d times after first sync, want 1", notified)
	}

	// Re-syncing the exact same values is a no-op: no observer and no settings.json rewrite.
	res, err = caller.SyncDevice(map[string]any{
		"notificationsEnabled": false,
		"notifyTurnComplete":   false,
	})
	if err != nil {
		t.Fatalf("repeat SyncDevice: %v", err)
	}
	if len(res.Skipped) != 0 {
		t.Fatalf("repeat skipped = %+v, want empty", res.Skipped)
	}
	if notified != 1 {
		t.Fatalf("observer fired %d times after unchanged sync, want 1", notified)
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("settings.json should not be written for unchanged device sync (err=%v)", err)
	}
}

func TestStripRetiredWireKeys(t *testing.T) {
	t.Parallel()
	original := map[string]any{
		"activityRunDefault":   "collapsed",
		"notificationsEnabled": false,
	}
	cleaned, stripped := StripRetiredWireKeys(original)
	if stripped != 1 {
		t.Fatalf("stripped = %d, want 1", stripped)
	}
	if _, has := cleaned["activityRunDefault"]; has {
		t.Fatal("retired key still present in cleaned map")
	}
	if cleaned["notificationsEnabled"] != false {
		t.Fatalf("cleaned = %+v, want notificationsEnabled=false", cleaned)
	}
	if _, has := original["activityRunDefault"]; !has {
		t.Fatal("StripRetiredWireKeys mutated caller input map")
	}
}

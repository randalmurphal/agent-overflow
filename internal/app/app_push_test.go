package app

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/push"
	"agent-overflow/internal/store"
)

type fakePushSender struct {
	mu           sync.Mutex
	sent         []push.Message
	relinquished []string
	answer       map[string]error // keyed by GrantID
}

func (f *fakePushSender) Send(_ context.Context, message push.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, message)
	return f.answer[message.GrantID]
}

func (f *fakePushSender) RelinquishGrant(_ context.Context, grantID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.relinquished = append(f.relinquished, grantID)
	return nil
}

func (f *fakePushSender) messages() []push.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]push.Message(nil), f.sent...)
}

func (f *fakePushSender) grantIDs() []string {
	out := []string{}
	for _, message := range f.messages() {
		out = append(out, message.GrantID)
	}
	return out
}

func testPushKeyBytes(seed byte) []byte {
	key := make([]byte, push.EncKeyBytes)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return key
}

func testPushKeyB64(seed byte) string {
	return base64.RawURLEncoding.EncodeToString(testPushKeyBytes(seed))
}

func pushApp(t *testing.T) (*App, *fakePushSender) {
	t.Helper()
	app := withTierStore(t, identityApp(t))
	app.storeIdentity.Store(&store.Identity{BackendID: "backend-under-test"})
	sender := &fakePushSender{answer: map[string]error{}}
	app.installPushSender(sender, "relay.test.invalid")
	return app, sender
}

func pairPhone(t *testing.T, app *App, thumbprint, grantID string) store.Session {
	t.Helper()
	state := app.identityState()
	link, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       identity.Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	redemption, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
		Token: link.Token, Proof: identity.DeviceProof{Value: thumbprint},
		Label: "a phone", Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason.Code())
	}
	if _, err := state.sessions.ConfirmPairing(link.Link.ID); err != nil {
		t.Fatalf("ConfirmPairing: %v", err)
	}
	session, err := app.store.GetSession(redemption.Tokens.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if grantID != "" {
		if err := app.RegisterPushGrant(callFrom(session.ID, false), "android", grantID, "secret-"+grantID, testPushKeyB64(1)); err != nil {
			t.Fatalf("RegisterPushGrant: %v", err)
		}
	}
	return session
}

func firedPush(t *testing.T, app *App, send notify.Send) []push.Message {
	t.Helper()
	app.pushFanout(send)
	app.push.queue.Wait()
	sender := app.currentPushSender()
	fake, ok := sender.(*fakePushSender)
	if !ok {
		t.Fatalf("sender = %T, want fakePushSender", sender)
	}
	return fake.messages()
}

func turnCompleteSend() notify.Send {
	return notify.Send{
		ID:     "thread:" + mappingThreadID,
		Kind:   notify.KindTurnComplete,
		Title:  "Rewrite the parser",
		Body:   "Completed",
		Target: notify.Target{Kind: "thread", ThreadID: mappingThreadID},
	}
}

func retractSend() notify.Send {
	return notify.Send{ID: "thread:" + mappingThreadID, Kind: notify.KindTurnComplete, Retract: true}
}

func TestAWokenPhoneReceivesE2EEEnvelopeWithRealThreadTitle(t *testing.T) {
	t.Parallel()
	app, _ := pushApp(t)
	pairPhone(t, app, "thumb-phone", "grant-phone")

	messages := firedPush(t, app, turnCompleteSend())
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(messages))
	}
	msg := messages[0]
	if msg.GrantID != "grant-phone" || msg.SendSecret != "secret-grant-phone" {
		t.Fatalf("grant = %q/%q", msg.GrantID, msg.SendSecret)
	}
	if msg.Tag != "thread:"+mappingThreadID || msg.Priority != "high" {
		t.Fatalf("tag/priority = %q/%q", msg.Tag, msg.Priority)
	}
	// Ciphertext hides the thread title from the relay and Google.
	if strings.Contains(msg.Payload, "Rewrite the parser") {
		t.Fatal("encrypted payload leaked thread title in plaintext")
	}
	// Phone decrypts with its per-grant AES-256-GCM key and sees the real title.
	env, err := push.DecryptEnvelope("grant-phone", testPushKeyBytes(1), msg.Payload)
	if err != nil {
		t.Fatalf("DecryptEnvelope: %v", err)
	}
	if env.Title != "Rewrite the parser" || env.Body != "Completed" || env.Backend != "backend-under-test" || env.Rev != 1 {
		t.Fatalf("decrypted envelope = %+v", env)
	}
	if env.Target == "" {
		t.Fatal("missing target in decrypted envelope")
	}
}

func TestAPhoneIsWokenOnItsOwnPreferences(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	quiet := pairPhone(t, app, "thumb-quiet", "grant-quiet")
	loud := pairPhone(t, app, "thumb-loud", "grant-loud")

	if _, err := app.UpdateSettings(callFrom(quiet.ID, false), map[string]any{
		"notifyTurnComplete": false,
	}); err != nil {
		t.Fatalf("UpdateSettings quiet: %v", err)
	}

	firedPush(t, app, turnCompleteSend())
	if got := sender.grantIDs(); len(got) != 1 || got[0] != "grant-loud" {
		t.Fatalf("woken = %v, want only grant-loud", got)
	}

	if _, err := app.UpdateSettings(callFrom(loud.ID, false), map[string]any{
		"notificationsEnabled": false,
	}); err != nil {
		t.Fatalf("UpdateSettings loud: %v", err)
	}
	before := len(sender.messages())
	firedPush(t, app, turnCompleteSend())
	if len(sender.messages()) != before {
		t.Fatal("a phone with notifications off was woken")
	}
}

func TestRetractionBypassesPreferencesAndIncreasesRevision(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	phone := pairPhone(t, app, "thumb-phone", "grant-phone")

	firedPush(t, app, turnCompleteSend())
	if _, err := app.UpdateSettings(callFrom(phone.ID, false), map[string]any{
		"notificationsEnabled": false,
	}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	firedPush(t, app, retractSend())
	msgs := sender.messages()
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2 (alert + retract)", len(msgs))
	}
	if msgs[1].Priority != "normal" || !msgs[1].Envelope.Retract || msgs[1].Envelope.Rev <= msgs[0].Envelope.Rev {
		t.Fatalf("retract msg = %+v (prev rev=%d)", msgs[1], msgs[0].Envelope.Rev)
	}
}

func TestGrantGoneDeletesConditionallyAndAddressSuspendedKeepsGrant(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	phoneA := pairPhone(t, app, "thumb-a", "grant-a")
	pairPhone(t, app, "thumb-b", "grant-b")

	sender.answer["grant-a"] = push.ErrGrantGone
	sender.answer["grant-b"] = push.ErrAddressSuspended

	firedPush(t, app, turnCompleteSend())

	live, err := app.store.LivePushGrants(app.pushNowMs())
	if err != nil {
		t.Fatalf("LivePushGrants: %v", err)
	}
	if len(live) != 1 || live[0].GrantID != "grant-b" {
		t.Fatalf("live grants = %+v, want grant-a deleted and grant-b preserved on ErrAddressSuspended", live)
	}
	status, err := app.GetPushSenderStatus()
	if err != nil {
		t.Fatalf("GetPushSenderStatus: %v", err)
	}
	if !strings.Contains(status.LastError, "refresh") {
		t.Fatalf("LastError = %q, want visible refresh notice on ErrAddressSuspended", status.LastError)
	}

	// Late ErrGrantGone for an old grant does not delete a newly rotated grant.
	if err := app.RegisterPushGrant(callFrom(phoneA.ID, false), "android", "grant-old", "sec-old", testPushKeyB64(2)); err != nil {
		t.Fatalf("RegisterPushGrant old: %v", err)
	}
	app.installPushSender(&funcPushSender{fn: func(_ context.Context, msg push.Message) error {
		if msg.GrantID == "grant-old" {
			if err := app.RegisterPushGrant(callFrom(phoneA.ID, false), "android", "grant-new", "sec-new", testPushKeyB64(3)); err != nil {
				return err
			}
			return push.ErrGrantGone
		}
		return nil
	}}, "relay.test.invalid")
	app.pushFanout(turnCompleteSend())
	app.push.queue.Wait()

	live, err = app.store.LivePushGrants(app.pushNowMs())
	if err != nil {
		t.Fatalf("LivePushGrants after rotation: %v", err)
	}
	foundNew := false
	for _, g := range live {
		if g.DeviceID == phoneA.DeviceID && g.GrantID == "grant-new" {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("live = %+v, want grant-new preserved", live)
	}
}

func TestUnregisterPushGrantRelinquishesAtRelay(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	phone := pairPhone(t, app, "thumb-phone", "grant-rel")

	if err := app.UnregisterPushGrant(callFrom(phone.ID, false)); err != nil {
		t.Fatalf("UnregisterPushGrant: %v", err)
	}
	app.push.queue.Wait()

	live, err := app.store.LivePushGrants(app.pushNowMs())
	if err != nil {
		t.Fatalf("LivePushGrants: %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("live = %+v, want empty", live)
	}
	sender.mu.Lock()
	rel := append([]string(nil), sender.relinquished...)
	sender.mu.Unlock()
	if len(rel) != 1 || rel[0] != "grant-rel" {
		t.Fatalf("relinquished = %v, want [grant-rel]", rel)
	}
}

func TestRegisterPushGrantRejectsInvalidInputsAndLocalChannel(t *testing.T) {
	t.Parallel()
	app, _ := pushApp(t)
	phone := pairPhone(t, app, "thumb-phone", "")
	ctx := callFrom(phone.ID, false)

	for _, tc := range []struct {
		name, platform, grantID, secret, encKey string
	}{
		{"bad platform", "windows", "g", "s", testPushKeyB64(1)},
		{"empty grant", "android", "", "s", testPushKeyB64(1)},
		{"empty secret", "android", "g", "", testPushKeyB64(1)},
		{"short key", "android", "g", "s", base64.RawURLEncoding.EncodeToString([]byte("short"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := app.RegisterPushGrant(ctx, tc.platform, tc.grantID, tc.secret, tc.encKey); err == nil {
				t.Fatalf("accepted %s", tc.name)
			}
		})
	}
	if err := app.RegisterPushGrant(context.Background(), "android", "g", "s", testPushKeyB64(1)); err == nil {
		t.Fatal("accepted call with no session")
	}
}

func TestOneDevicesSuccessDoesNotClearAnothersPushError(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	pairPhone(t, app, "thumb-a", "grant-a")
	pairPhone(t, app, "thumb-b", "grant-b")
	sender.answer["grant-a"] = errors.New("phone A failed")

	firedPush(t, app, turnCompleteSend())
	status, err := app.GetPushSenderStatus()
	if err != nil {
		t.Fatalf("GetPushSenderStatus: %v", err)
	}
	if !strings.Contains(status.LastError, "phone A failed") {
		t.Fatalf("LastError = %q, want phone A's error preserved", status.LastError)
	}
}

func TestRevokingSecondDeviceMidFanoutStopsSecondSend(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	phoneA := pairPhone(t, app, "thumb-a", "grant-a")
	phoneB := pairPhone(t, app, "thumb-b", "grant-b")

	firstEntered := make(chan string, 1)
	release := make(chan struct{})
	var once sync.Once
	app.installPushSender(&funcPushSender{fn: func(ctx context.Context, msg push.Message) error {
		once.Do(func() {
			firstEntered <- msg.GrantID
			<-release
		})
		return sender.Send(ctx, msg)
	}}, "relay.test.invalid")

	app.pushFanout(turnCompleteSend())
	firstGrant := <-firstEntered
	secondDeviceID := phoneB.DeviceID
	if firstGrant == "grant-b" {
		secondDeviceID = phoneA.DeviceID
	}
	if _, err := app.RevokeAccessDevice(secondDeviceID); err != nil {
		t.Fatalf("RevokeAccessDevice: %v", err)
	}
	close(release)
	app.push.queue.Wait()

	if got := sender.grantIDs(); len(got) != 1 || got[0] != firstGrant {
		t.Fatalf("sent grants = %v, want only first in-flight device %q", got, firstGrant)
	}
}

func TestStaleSenderFailureDoesNotPolluteNewSenderStatus(t *testing.T) {
	t.Parallel()
	app, _ := pushApp(t)
	pairPhone(t, app, "thumb-phone", "grant-phone")

	entered := make(chan struct{})
	release := make(chan struct{})
	app.installPushSender(&funcPushSender{fn: func(_ context.Context, _ push.Message) error {
		close(entered)
		<-release
		return errors.New("old sender failed")
	}}, "old.relay.invalid")

	app.pushFanout(turnCompleteSend())
	<-entered

	app.installPushSender(&fakePushSender{answer: map[string]error{}}, "new.relay.invalid")
	close(release)
	app.push.queue.Wait()

	status, err := app.GetPushSenderStatus()
	if err != nil {
		t.Fatalf("GetPushSenderStatus: %v", err)
	}
	if status.LastError != "" || status.RelayHost != "new.relay.invalid" {
		t.Fatalf("status = %+v, want empty LastError and new.relay.invalid", status)
	}
}

func TestGlobalAndDepartedDeviceErrorsPruneOnNextLiveRead(t *testing.T) {
	t.Parallel()
	app, _ := pushApp(t)
	pairPhone(t, app, "thumb-phone", "grant-phone")

	_, gen := app.currentPushSenderState()
	app.recordPushFailure(gen, "", notify.KindTurnComplete, errors.New("transient db error"))
	app.recordPushFailure(gen, "departed-device", notify.KindTurnComplete, errors.New("old phone failed"))

	firedPush(t, app, turnCompleteSend())
	status, err := app.GetPushSenderStatus()
	if err != nil {
		t.Fatalf("GetPushSenderStatus: %v", err)
	}
	if status.LastError != "" {
		t.Fatalf("LastError = %q, want cleared after recovery", status.LastError)
	}
}

func TestNonThreadRetractionIsSentAcrossRestartWhenDeliveredMapIsEmpty(t *testing.T) {
	t.Parallel()
	app, sender := pushApp(t)
	pairPhone(t, app, "thumb-phone", "grant-phone")

	firedPush(t, app, notify.Send{ID: "thread:never-sent", Kind: notify.KindTurnComplete, Retract: true})
	if len(sender.messages()) != 0 {
		t.Fatalf("blind thread: retraction sent %d messages, want 0", len(sender.messages()))
	}
	firedPush(t, app, notify.Send{ID: "deferred-migration", Kind: notify.KindAppUpdate, Retract: true})
	if len(sender.messages()) != 1 || sender.messages()[0].Tag != "deferred-migration" {
		t.Fatalf("non-thread retraction = %+v", sender.messages())
	}
}

func TestConcurrentPublishNotificationFailuresAreRaceFree(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.osNotifications = &failingNotificationSender{err: &NotificationError{Code: NotificationAuthorizationDenied, Cause: errors.New("denied")}}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = app.publishNotification(notify.Send{
				ID:     "workflow-item:race-" + string(rune('a'+n)),
				Kind:   notify.KindWorkflowAttention,
				Title:  "Needs attention",
				Target: notify.Target{Kind: notify.TargetNone},
			})
		}(i)
	}
	wg.Wait()
}

type failingNotificationSender struct{ err error }

func (f *failingNotificationSender) send(notify.Send) error { return f.err }

type funcPushSender struct {
	fn func(context.Context, push.Message) error
}

func (f *funcPushSender) Send(ctx context.Context, message push.Message) error {
	return f.fn(ctx, message)
}

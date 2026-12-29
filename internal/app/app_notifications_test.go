package app

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"agent-overflow/internal/notify"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// testSend is a valid presentation with the parts a test does not care
// about filled in. Every notifyOS test builds from it, so a new field on the
// wire shape lands in one place here rather than in a dozen literals.
func testSend(target notify.Target) notify.Send {
	return notify.Send{
		ID:     "test-notification",
		Kind:   notify.KindTurnComplete,
		Title:  "Done",
		Body:   "The task completed",
		Target: target,
	}
}

func TestNotifyOSUnavailableIsTypedAndVisible(t *testing.T) {
	t.Parallel()
	err := (&App{}).notifyOS(testSend(notify.Target{Kind: "none"}))
	var notificationErr *NotificationError
	if !errors.As(err, &notificationErr) {
		t.Fatalf("notifyOS error = %v, want *NotificationError", err)
	}
	if notificationErr.Code != NotificationUnavailable {
		t.Fatalf("notification error code = %q, want %q", notificationErr.Code, NotificationUnavailable)
	}
	if !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("notifyOS error = %q, want visible unavailable message", err)
	}
}

func TestNotifyOSRejectsOversizedContentBeforeRouting(t *testing.T) {
	t.Parallel()
	a := &App{osNotifications: unavailableNotificationSender{reason: errors.New("should not be reached")}}
	oversized := testSend(notify.Target{Kind: "none"})
	oversized.Title = strings.Repeat("x", notify.MaxTitleBytes+1)
	if err := a.notifyOS(oversized); err == nil || !strings.Contains(err.Error(), "title exceeds") {
		t.Fatalf("oversized title error = %v", err)
	}
	oversized = testSend(notify.Target{Kind: "none"})
	oversized.Body = strings.Repeat("x", notify.MaxBodyBytes+1)
	if err := a.notifyOS(oversized); err == nil || !strings.Contains(err.Error(), "body exceeds") {
		t.Fatalf("oversized body error = %v", err)
	}
}

// TestNotifyOSRefusesAnUndeclaredKind: the preference gate switches on the
// kind, so a send naming one this build has never heard of is a preference
// nobody can express. It is refused at the pipe rather than defaulted into
// "always show".
func TestNotifyOSRefusesAnUndeclaredKind(t *testing.T) {
	t.Parallel()
	a := &App{osNotifications: unavailableNotificationSender{reason: errors.New("should not be reached")}}
	send := testSend(notify.Target{Kind: "none"})
	send.Kind = "turn-finished-maybe"
	if err := a.notifyOS(send); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("undeclared kind error = %v", err)
	}
}

func TestActivateNotificationTargetEmitsTypedPayload(t *testing.T) {
	t.Parallel()
	var eventName string
	var payload any
	a := &App{}
	a.setTestEmitHook(func(name string, data any) {
		eventName = name
		payload = data
	})
	target := notify.Target{Kind: "thread", ThreadID: "thread-123"}
	if err := a.NotificationActivated(target); err != nil {
		t.Fatalf("NotificationActivated: %v", err)
	}
	if eventName != notify.ActivatedChannel {
		t.Fatalf("event name = %q, want %q", eventName, notify.ActivatedChannel)
	}
	if !reflect.DeepEqual(payload, target) {
		t.Fatalf("payload = %#v, want %#v", payload, target)
	}
}

func TestTransportNotificationSenderPublishesTypedPayload(t *testing.T) {
	t.Parallel()
	bus := transport.NewEventBus(8)
	t.Cleanup(bus.Close)
	a := &App{}
	a.SetEventBus(bus)
	a.osNotifications = newTransportNotificationSender(a)
	target := notify.Target{Kind: "thread", ThreadID: "thread-123"}

	send := testSend(target)
	send.Title, send.Body = "Ready", "Open the finished thread"
	if err := a.notifyOS(send); err != nil {
		t.Fatalf("notifyOS: %v", err)
	}
	events := bus.Replay(map[string]uint64{notify.PresentChannel: 0})
	if len(events) != 1 {
		t.Fatalf("replayed events = %d, want 1", len(events))
	}
	// Replayed events carry the pre-encoded wire frame only (the ring
	// drops Data to avoid double retention) — decode through the frame.
	var frame transport.ServerFrame
	if err := json.Unmarshal(events[0].WireBytes, &frame); err != nil {
		t.Fatalf("decode notification wire frame: %v", err)
	}
	var got notify.Send
	if err := json.Unmarshal(frame.Data, &got); err != nil {
		t.Fatalf("decode notification send: %v", err)
	}
	if got.ID == "" || got.Title != "Ready" || got.Body != "Open the finished thread" {
		t.Fatalf("notification payload = %#v", got)
	}
	if !reflect.DeepEqual(got.Target, target) {
		t.Fatalf("target = %#v, want %#v", got.Target, target)
	}
}

func TestHarnessNotifySurfacesDegradedSendAndSynthesizesActivation(t *testing.T) {
	t.Parallel()
	var eventName string
	a := &App{}
	a.setTestEmitHook(func(name string, _ any) { eventName = name })
	a.osNotifications = unavailableNotificationSender{reason: errors.New("headless harness")}
	h := NewHarness(a, HarnessPaths{})

	err := h.HarnessNotify("Ready", "Body", notify.Target{Kind: "none"})
	var notificationErr *NotificationError
	if !errors.As(err, &notificationErr) || notificationErr.Code != NotificationUnavailable {
		t.Fatalf("HarnessNotify error = %v, want unavailable notification error", err)
	}
	if eventName != notify.ActivatedChannel {
		t.Fatalf("activation event = %q, want %q", eventName, notify.ActivatedChannel)
	}
}

// TestIsolatedBootInstallsTheRealNotificationSender: --harness and --soak
// used to take a refusal stub, which made HarnessNotify answer "OS
// notifications are unavailable" before emitting anything — so the e2e
// spec covering the notification pipe asserted the stub's error text and
// the emission path was never executed at all.
func TestIsolatedBootInstallsTheRealNotificationSender(t *testing.T) {
	t.Parallel()
	app := NewApp()
	ConfigureIsolation(app, IsolationConfig{
		CredentialHome: t.TempDir(),
		ProviderBinary: "/nonexistent/ao-mockprovider",
	})
	if _, ok := app.osNotifications.(*transportNotificationSender); !ok {
		t.Fatalf("isolated boot installed %T, want the production transport sender", app.osNotifications)
	}

	// And it actually emits: the bus is wired after the App is built (as
	// bootTransport does), which the sender must tolerate because it
	// resolves the bus per send.
	bus := transport.NewEventBus(8)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)

	h := NewHarness(app, HarnessPaths{})
	target := notify.Target{Kind: "thread", ThreadID: "thread-abc"}
	if err := h.HarnessNotify("Ready", "Open the finished thread", target); err != nil {
		t.Fatalf("HarnessNotify on an isolated boot: %v", err)
	}

	events := bus.Replay(map[string]uint64{notify.PresentChannel: 0})
	if len(events) != 1 {
		t.Fatalf("replayed notification:send events = %d, want 1", len(events))
	}
	var frame transport.ServerFrame
	if err := json.Unmarshal(events[0].WireBytes, &frame); err != nil {
		t.Fatalf("decode wire frame: %v", err)
	}
	var got notify.Send
	if err := json.Unmarshal(frame.Data, &got); err != nil {
		t.Fatalf("decode notification send: %v", err)
	}
	if got.ID == "" || got.Title != "Ready" || !reflect.DeepEqual(got.Target, target) {
		t.Fatalf("notification payload = %#v", got)
	}
}

// TestIsolatedNotificationSendSucceedsWithNoSubscriber pins the
// degradation: a headless harness has no launcher listening, and that
// must be a log line and a success, never an error the caller has to
// special-case.
func TestIsolatedNotificationSendSucceedsWithNoSubscriber(t *testing.T) {
	t.Parallel()
	app := NewApp()
	ConfigureIsolation(app, IsolationConfig{CredentialHome: t.TempDir()})
	bus := transport.NewEventBus(8)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)

	if got := bus.ChannelSubscriberCount(notify.PresentChannel); got != 0 {
		t.Fatalf("fixture has %d explicit subscribers, want none", got)
	}
	if err := app.notifyOS(testSend(notify.Target{Kind: "none"})); err != nil {
		t.Fatalf("send with no subscriber: %v, want success", err)
	}
}

func TestPublishNotificationBroadcastsUngatedEvenWhenHostSilenced(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	bus := transport.NewEventBus(8)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	hostRecorder := &recordingNotificationSender{}
	app.osNotifications = hostRecorder
	app.storeIdentity.Store(&store.Identity{BackendID: "host-uuid"})

	// Silence notifications on the host screen itself.
	if _, err := app.settings.Update(map[string]any{"notificationsEnabled": false}); err != nil {
		t.Fatalf("Update settings: %v", err)
	}

	send := testSend(notify.Target{Kind: notify.TargetThread, ThreadID: "t-1"})
	_ = app.publishNotification(send)

	// Host presenter stayed quiet.
	if got := hostRecorder.snapshot(); len(got) != 0 {
		t.Fatalf("host presenter raised %d banners while silenced, want 0", len(got))
	}
	// Remote feed (notification:send) still received the canonical ungated event
	// with Silent left false (only producer intentional-quiet rides on Send).
	events := bus.Replay(map[string]uint64{notify.SendChannel: 0})
	if len(events) != 1 {
		t.Fatalf("notification:send events = %d, want 1", len(events))
	}
	var frame transport.ServerFrame
	if err := json.Unmarshal(events[0].WireBytes, &frame); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	var got notify.Send
	if err := json.Unmarshal(frame.Data, &got); err != nil {
		t.Fatalf("decode send: %v", err)
	}
	if got.Silent {
		t.Fatalf("broadcast notification:send mutated Silent=true from host settings")
	}
	if got.Target.BackendID != "host-uuid" {
		t.Fatalf("broadcast target backendId = %q, want host-uuid", got.Target.BackendID)
	}
}

func TestHostBannerFallsBackToPlatformSoundWhenNoLoopbackRendererConnected(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	bus := transport.NewEventBus(8)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)
	hostRecorder := &recordingNotificationSender{}
	app.osNotifications = hostRecorder

	// Built-in in-app cue (swoosh) selected, sounds enabled.
	if _, err := app.settings.Update(map[string]any{
		"notificationSoundsEnabled":  true,
		"notifySoundTurnComplete":    true,
		"notifySoundCueTurnComplete": settings.NotifyCueSwoosh,
	}); err != nil {
		t.Fatalf("Update settings: %v", err)
	}

	// With NO loopback SPA subscriber (e.g. minimized Windows WebView2 suspended),
	// the OS banner must NOT be silenced so the platform sound plays as fallback.
	if err := app.notifyOS(testSend(notify.Target{Kind: notify.TargetNone})); err != nil {
		t.Fatalf("notifyOS without renderer: %v", err)
	}
	sends := hostRecorder.snapshot()
	if len(sends) != 1 || sends[0].Silent {
		t.Fatalf("without renderer: sends = %+v, want Silent=false fallback", sends)
	}

	// Once a loopback SPA subscriber is connected, the OS banner IS silenced so
	// only the in-app cue plays (no double sound).
	spa := bus.Subscribe()
	spa.SetOriginLoopback(true)
	t.Cleanup(spa.Close)
	if err := app.notifyOS(testSend(notify.Target{Kind: notify.TargetNone})); err != nil {
		t.Fatalf("notifyOS with renderer: %v", err)
	}
	sends = hostRecorder.snapshot()
	if len(sends) != 2 || !sends[1].Silent {
		t.Fatalf("with renderer: sends = %+v, want Silent=true to avoid double sound", sends)
	}
}

// unavailableNotificationSender refuses every send with a typed
// NotificationUnavailable, the code the platform senders in
// app_notifications_desktop.go return when the OS itself refuses.
type unavailableNotificationSender struct {
	reason error
}

func (s unavailableNotificationSender) send(notify.Send) error {
	return &NotificationError{Code: NotificationUnavailable, Cause: s.reason}
}

// TestEveryGateDecisionLogsOneLineWithoutContent: "my notification settings
// do not apply" is answered from the log, so every presentation notifyOS
// judges leaves exactly one line naming the outcome and the settings and
// presence the gate read, and never the title or body. Serial: it captures
// the process-global logger.
func TestEveryGateDecisionLogsOneLineWithoutContent(t *testing.T) {
	const title, body = "TITLE-MUST-NOT-LOG", "BODY-MUST-NOT-LOG"
	send := func(hidden bool) notify.Send {
		s := threadSend()
		s.Title, s.Body, s.HiddenThread = title, body, hidden
		return s
	}
	prefix := "notifications: decision id=thread:" + mappingThreadID + " kind=turn-complete target=thread thread=" + mappingThreadID
	cases := []struct {
		name  string
		setup func(t *testing.T) *App
		send  notify.Send
		want  string
	}{{
		name: "sent, focused but the thread is not visible",
		setup: func(t *testing.T) *App {
			app, _, subscriber := attendedApp(t)
			quietWhen(t, app, settings.NotifyQuietWhenFocusedAndThreadVisible)
			subscriber.SetPresence(true, nil)
			return app
		},
		send: send(false),
		want: prefix + " hidden=false outcome=sent notifications_on=true kind_allowed=true quiet_when=focusedAndThreadVisible hidden_threads=false presence=read focused=true thread_visible=false",
	}, {
		name: "held, the screen is attended",
		setup: func(t *testing.T) *App {
			app, _, subscriber := attendedApp(t)
			quietWhen(t, app, settings.NotifyQuietWhenFocusedAndThreadVisible)
			subscriber.SetPresence(true, []string{mappingThreadID})
			return app
		},
		send: send(false),
		want: prefix + " hidden=false outcome=screen_attended notifications_on=true kind_allowed=true quiet_when=focusedAndThreadVisible hidden_threads=false presence=read focused=true thread_visible=true",
	}, {
		name: "held, the kind is turned off",
		setup: func(t *testing.T) *App {
			app, _, subscriber := attendedApp(t)
			subscriber.SetPresence(true, []string{mappingThreadID})
			if _, err := app.settings.BackendScreen().Update(map[string]any{"notifyTurnComplete": false}); err != nil {
				t.Fatalf("turn the kind off: %v", err)
			}
			return app
		},
		send: send(false),
		want: prefix + " hidden=false outcome=suppressed notifications_on=true kind_allowed=false quiet_when=focused hidden_threads=false presence=not_asked",
	}, {
		name: "held, a hidden thread without the opt-in",
		setup: func(t *testing.T) *App {
			app, _, _ := attendedApp(t)
			return app
		},
		send: send(true),
		want: prefix + " hidden=true outcome=hidden_thread notifications_on=true kind_allowed=true quiet_when=focused hidden_threads=false presence=not_asked",
	}, {
		name: "sent, no event bus",
		setup: func(t *testing.T) *App {
			app, _ := newNotificationMappingApp(t)
			return app
		},
		send: send(false),
		want: prefix + " hidden=false outcome=sent notifications_on=true kind_allowed=true quiet_when=focused hidden_threads=false presence=no_bus",
	}, {
		name: "a retraction is not a decision",
		setup: func(t *testing.T) *App {
			app, _, _ := attendedApp(t)
			return app
		},
		send: notify.Send{ID: "thread:" + mappingThreadID, Kind: notify.KindTurnComplete, Retract: true},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := tc.setup(t)
			read := captureDefaultLog(t)
			_ = app.notifyOS(tc.send)
			logged := read()
			if strings.Contains(logged, title) || strings.Contains(logged, body) {
				t.Fatalf("log carries the notification's content:\n%s", logged)
			}
			var got []string
			for _, line := range strings.Split(logged, "\n") {
				if i := strings.Index(line, "notifications: decision "); i >= 0 {
					got = append(got, line[i:])
				}
			}
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("decision lines:\n got %q\nwant %q", got, want)
			}
		})
	}
}

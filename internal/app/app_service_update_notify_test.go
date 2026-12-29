package app

import (
	"strings"
	"testing"
	"unicode/utf8"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/push"
	"agent-overflow/internal/supervise"
)

// updateNoticeApp is a backend with a notifying screen (the recorder) and one
// paired phone (the fake push sender): the two places a notification goes.
func updateNoticeApp(t *testing.T) (*App, *recordingNotificationSender, *fakePushSender) {
	t.Helper()
	app, phone := pushApp(t)
	recorder := &recordingNotificationSender{}
	app.osNotifications = recorder
	pairPhone(t, app, "thumb-phone", "token-phone")
	return app, recorder, phone
}

// updateNotices waits for both queues and answers what each place was sent.
func updateNotices(app *App, recorder *recordingNotificationSender, phone *fakePushSender) ([]notify.Send, []push.Message) {
	app.notifications.queue.Wait()
	app.push.queue.Wait()
	return recorder.snapshot(), phone.messages()
}

// outcomeOfBoot is what the serve boot hands ActivateUnattendedWork for a
// supervisor selection (main_serve_supervisor.go activationOutcome).
func outcomeOfBoot(selection supervise.Selection) ServiceUpdateOutcome {
	return ServiceUpdateOutcome{
		UpdateID: selection.UpdateID,
		Outcome:  string(selection.Outcome),
		Version:  selection.Version,
		Target:   selection.Target,
		Reason:   selection.Reason,
	}
}

// A settled update notifies the screen and the phone once, on the boot the
// supervisor hands the verdict to. The boots after it are handed nothing, so
// they announce nothing, whichever way the update ended.
func TestASettledUpdateNotifiesScreensAndPhonesOnce(t *testing.T) {
	t.Parallel()
	for _, settled := range []supervise.UpdateState{
		supervise.UpdateCommitted, supervise.UpdateRolledBack, supervise.UpdateFailed,
	} {
		t.Run(string(settled), func(t *testing.T) {
			t.Parallel()
			app, recorder, phone := updateNoticeApp(t)
			state := supervise.State{
				Schema: supervise.StateSchema, ActiveVersion: "1.4.0",
				Update: &supervise.UpdateRecord{
					ID: "upd-7", State: settled, From: "1.4.0", To: "1.5.0",
					Reason: "the new version reported no progress",
				},
			}

			first, err := state.Select()
			if err != nil {
				t.Fatalf("Select: %v", err)
			}
			ActivateUnattendedWork(app, outcomeOfBoot(first))
			sends, pushes := updateNotices(app, recorder, phone)
			if len(sends) != 1 || len(pushes) != 1 {
				t.Fatalf("the verdict reached %d screens and %d phones, want one each: %+v", len(sends), len(pushes), sends)
			}
			send := sends[0]
			if send.ID != "service-update:upd-7" || send.Kind != notify.KindAppUpdate {
				t.Errorf("send = %+v, want the update's own id and the app-update kind", send)
			}
			if send.Target.BackendID == "" {
				t.Errorf("the send names no backend for a click to route to: %+v", send.Target)
			}
			if pushes[0].Data[push.KeyKind] != string(notify.KindAppUpdate) {
				t.Errorf("the phone was told kind %q, want %q", pushes[0].Data[push.KeyKind], notify.KindAppUpdate)
			}
			wantTitle := "Update to version 1.5.0 on "
			if settled == supervise.UpdateCommitted {
				wantTitle = "updated to version 1.5.0"
			}
			if !strings.Contains(send.Title, wantTitle) {
				t.Errorf("title = %q, want it to contain %q", send.Title, wantTitle)
			}

			// The next boot: the supervisor recorded the delivery, so the
			// selection carries no verdict and nothing is announced again.
			reported, changed, err := state.MarkReported()
			if err != nil || !changed {
				t.Fatalf("MarkReported = (%t, %v)", changed, err)
			}
			next, err := reported.Select()
			if err != nil {
				t.Fatalf("Select after reporting: %v", err)
			}
			ActivateUnattendedWork(app, outcomeOfBoot(next))
			sends, pushes = updateNotices(app, recorder, phone)
			if len(sends) != 1 || len(pushes) != 1 {
				t.Fatalf("a later boot announced the verdict again: %d screens, %d phones", len(sends), len(pushes))
			}
		})
	}
}

// The copy: which computer, which version, and for an update that did not
// commit, what runs instead and why, within the notification budgets.
func TestServiceUpdateOutcomeNotificationCopy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		outcome    ServiceUpdateOutcome
		computer   string
		title      string
		body       string
		suppressed bool
	}{
		{
			name:     "committed",
			outcome:  ServiceUpdateOutcome{UpdateID: "u1", Outcome: "committed", Version: "1.5.0", Target: "1.5.0"},
			computer: "ryzen-shine",
			title:    "ryzen-shine updated to version 1.5.0",
		},
		{
			name: "rolled back redacts raw reason on threads:read feed",
			outcome: ServiceUpdateOutcome{
				UpdateID: "u2", Outcome: "rolled-back", Version: "1.4.0", Target: "1.5.0",
				Reason: "the new version reported no progress within 2m0s of starting",
			},
			computer: "ryzen-shine",
			title:    "Update to version 1.5.0 on ryzen-shine rolled back",
			body:     "Still running version 1.4.0.",
		},
		{
			name:     "failed without a reason",
			outcome:  ServiceUpdateOutcome{UpdateID: "u3", Outcome: "failed", Version: "1.4.0", Target: "1.5.0"},
			computer: "ryzen-shine",
			title:    "Update to version 1.5.0 on ryzen-shine didn't apply",
			body:     "Still running version 1.4.0.",
		},
		{
			name:     "an older supervisor names no target",
			outcome:  ServiceUpdateOutcome{UpdateID: "u4", Outcome: "rolled-back", Version: "1.4.0"},
			computer: "",
			title:    "Update to version 1.4.0 on Your computer rolled back",
			body:     "Still running version 1.4.0.",
		},
		{
			name:       "no verdict",
			outcome:    ServiceUpdateOutcome{UpdateID: "u5"},
			suppressed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			notification, ok := serviceUpdateOutcomeNotification(tc.outcome, tc.computer)
			if ok == tc.suppressed {
				t.Fatalf("ok = %t, want %t", ok, !tc.suppressed)
			}
			if tc.suppressed {
				return
			}
			send := notification.Send
			if send.Title != tc.title || send.Body != tc.body {
				t.Errorf("copy = %q / %q, want %q / %q", send.Title, send.Body, tc.title, tc.body)
			}
			if err := notify.ValidateSend(send); err != nil {
				t.Errorf("ValidateSend: %v", err)
			}
		})
	}

	long := strings.Repeat("a long computer name ", 10)
	reason := strings.Repeat("a reason that keeps going ", 20)
	notification, ok := serviceUpdateOutcomeNotification(ServiceUpdateOutcome{
		UpdateID: "u6", Outcome: "rolled-back", Version: "1.4.0", Target: "1.5.0", Reason: reason,
	}, long)
	if !ok {
		t.Fatal("a long rollback was suppressed")
	}
	send := notification.Send
	if n := utf8.RuneCountInString(send.Title); n > notify.MaxTitleRunes {
		t.Errorf("title is %d runes, over the %d budget: %q", n, notify.MaxTitleRunes, send.Title)
	}
	if !strings.HasSuffix(send.Title, "rolled back") {
		t.Errorf("the computer's name crowded out the verdict: %q", send.Title)
	}
	if n := utf8.RuneCountInString(send.Body); n > notify.MaxBodyRunes {
		t.Errorf("body is %d runes, over the %d budget: %q", n, notify.MaxBodyRunes, send.Body)
	}
}

// The desktop's and the WSL backend's "update didn't apply" notice reaches
// the phones as well as the screen, once, through the same queue as every
// other notification. A boot with nothing to report sends nothing.
func TestAnUnappliedUpdateNotifiesScreensAndPhones(t *testing.T) {
	t.Parallel()
	app, recorder, phone := updateNoticeApp(t)
	app.updater = appupdate.New("1.4.0", appupdate.Deps{})

	NotifyBootUpdateOutcome(app)
	if sends, pushes := updateNotices(app, recorder, phone); len(sends) != 0 || len(pushes) != 0 {
		t.Fatalf("a boot with no failure notified: %+v, %d pushes", sends, len(pushes))
	}

	ReportUnsuccessfulUpdate(app, "1.5.0", "the new version did not start")
	NotifyBootUpdateOutcome(app)
	sends, pushes := updateNotices(app, recorder, phone)
	if len(sends) != 1 || len(pushes) != 1 {
		t.Fatalf("the notice reached %d screens and %d phones, want one each", len(sends), len(pushes))
	}
	send := sends[0]
	if send.ID != "app-update-apply-failure" || send.Kind != notify.KindAppUpdate || send.Title != "Update didn't apply" {
		t.Errorf("send = %+v", send)
	}
	if send.Body != "The update did not apply. Check Settings for details." {
		t.Errorf("body = %q, want fixed non-diagnostic copy", send.Body)
	}
	if strings.Contains(send.Body, "the new version did not start") {
		t.Errorf("body leaked raw admin update reason onto threads:read feed: %q", send.Body)
	}
	if send.Target.BackendID == "" {
		t.Errorf("the send names no backend: %+v", send.Target)
	}
}

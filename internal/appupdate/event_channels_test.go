package appupdate

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/updater"

	"agent-overflow/internal/eventchan"
)

func TestBridgedEventValidatesPayloadsAndSuppressesCheckStage(t *testing.T) {
	rel := &updater.Release{Version: "1.2.3"}
	prog := updater.Progress{Written: 42, Total: 100}
	downloadErr := updater.ErrorInfo{Stage: updater.StageDownload, Message: "boom"}
	checkErr := updater.ErrorInfo{Stage: updater.StageCheck, Message: "offline"}

	for _, tc := range []struct {
		name      string
		eventName string
		data      any
		wantOK    bool
		wantChan  eventchan.Channel
	}{
		{"download started ptr", updater.EventDownloadStarted, rel, true, eventchan.UpdaterDownloadStarted},
		{"download started value", updater.EventDownloadStarted, *rel, true, eventchan.UpdaterDownloadStarted},
		{"download started nil", updater.EventDownloadStarted, nil, true, eventchan.UpdaterDownloadStarted},
		{"download started wrong type", updater.EventDownloadStarted, "bad", false, ""},
		{"progress value", updater.EventDownloadProgress, prog, true, eventchan.UpdaterProgress},
		{"progress ptr", updater.EventDownloadProgress, &prog, true, eventchan.UpdaterProgress},
		{"progress wrong type", updater.EventDownloadProgress, 123, false, ""},
		{"verifying", updater.EventVerifying, rel, true, eventchan.UpdaterVerifying},
		{"installing", updater.EventInstalling, rel, true, eventchan.UpdaterInstalling},
		{"ready", updater.EventUpdateReady, rel, true, eventchan.UpdaterReady},
		{"download error", updater.EventError, downloadErr, true, eventchan.UpdaterError},
		{"download error ptr", updater.EventError, &downloadErr, true, eventchan.UpdaterError},
		{"check stage error suppressed", updater.EventError, checkErr, false, ""},
		{"check stage error ptr suppressed", updater.EventError, &checkErr, false, ""},
		{"error wrong type", updater.EventError, "bad", false, ""},
		{"unknown framework event", updater.EventNoUpdate, nil, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := bridgedEvent(tc.eventName, tc.data)
			if ok != tc.wantOK {
				t.Fatalf("bridgedEvent(%q, %T) ok = %v, want %v", tc.eventName, tc.data, ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if got.Name() != tc.wantChan {
				t.Fatalf("channel = %q, want %q", got.Name(), tc.wantChan)
			}
		})
	}
}

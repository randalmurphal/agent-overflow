package appupdate

import (
	"log"

	"github.com/wailsapp/wails/v3/pkg/updater"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/selfupdate"
)

const (
	DownloadStartedChannel = eventchan.Typed[*updater.Release](eventchan.UpdaterDownloadStarted)
	ProgressChannel        = eventchan.Typed[updater.Progress](eventchan.UpdaterProgress)
	VerifyingChannel       = eventchan.Typed[*updater.Release](eventchan.UpdaterVerifying)
	InstallingChannel      = eventchan.Typed[*updater.Release](eventchan.UpdaterInstalling)
	ReadyChannel           = eventchan.Typed[*updater.Release](eventchan.UpdaterReady)
	ErrorChannel           = eventchan.Typed[updater.ErrorInfo](eventchan.UpdaterError)
	InstallChannel         = eventchan.Typed[selfupdate.InstallDirective](eventchan.UpdaterInstall)
)

var bridgedWailsEvents = []string{
	updater.EventDownloadStarted,
	updater.EventDownloadProgress,
	updater.EventVerifying,
	updater.EventInstalling,
	updater.EventUpdateReady,
	updater.EventError,
}

// BridgedEvents returns the Wails updater lifecycle events the desktop host
// must subscribe to. A new slice prevents callers from mutating the list.
func BridgedEvents() []string {
	return append([]string(nil), bridgedWailsEvents...)
}

func releasePayload(data any) (*updater.Release, bool) {
	switch v := data.(type) {
	case nil:
		return nil, true
	case *updater.Release:
		return v, true
	case updater.Release:
		cp := v
		return &cp, true
	default:
		return nil, false
	}
}

// bridgedEvent adapts a dynamic Wails updater framework event into a typed
// eventchan.Event, dropping check-stage errors and reporting unexpected
// upstream payload types rather than forwarding unvalidated values.
func bridgedEvent(name string, data any) (eventchan.Event, bool) {
	switch name {
	case updater.EventDownloadStarted:
		rel, ok := releasePayload(data)
		if !ok {
			log.Printf("updater: ignoring %s with unexpected payload type %T", name, data)
			return eventchan.Event{}, false
		}
		return DownloadStartedChannel.With(rel), true
	case updater.EventDownloadProgress:
		p, ok := data.(updater.Progress)
		if !ok {
			if ptr, ptrOK := data.(*updater.Progress); ptrOK && ptr != nil {
				p = *ptr
				ok = true
			}
		}
		if !ok {
			log.Printf("updater: ignoring %s with unexpected payload type %T", name, data)
			return eventchan.Event{}, false
		}
		return ProgressChannel.With(p), true
	case updater.EventVerifying:
		rel, ok := releasePayload(data)
		if !ok {
			log.Printf("updater: ignoring %s with unexpected payload type %T", name, data)
			return eventchan.Event{}, false
		}
		return VerifyingChannel.With(rel), true
	case updater.EventInstalling:
		rel, ok := releasePayload(data)
		if !ok {
			log.Printf("updater: ignoring %s with unexpected payload type %T", name, data)
			return eventchan.Event{}, false
		}
		return InstallingChannel.With(rel), true
	case updater.EventUpdateReady:
		rel, ok := releasePayload(data)
		if !ok {
			log.Printf("updater: ignoring %s with unexpected payload type %T", name, data)
			return eventchan.Event{}, false
		}
		return ReadyChannel.With(rel), true
	case updater.EventError:
		info, ok := data.(updater.ErrorInfo)
		if !ok {
			if ptr, ptrOK := data.(*updater.ErrorInfo); ptrOK && ptr != nil {
				info = *ptr
				ok = true
			}
		}
		if !ok {
			log.Printf("updater: ignoring %s with unexpected payload type %T", name, data)
			return eventchan.Event{}, false
		}
		if info.Stage == updater.StageCheck {
			return eventchan.Event{}, false
		}
		return ErrorChannel.With(info), true
	default:
		return eventchan.Event{}, false
	}
}

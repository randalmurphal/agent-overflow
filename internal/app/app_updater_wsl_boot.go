package app

import (
	"log"
	"runtime"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/wsldistro"
)

// initWSLUpdater resolves process-global boot inputs before crossing into the
// updater package. The WSL backend must be launched by the Windows launcher:
// its injected AppData path is both the feature gate and staging root.
// failure is the unsuccessful update the launcher passed on the argv.
func InitWSLUpdater(a *App, markerDir string, failure appupdate.LauncherFailure) {
	initWSLUpdaterIn(a, a.version, markerDir, failure)
}

func initWSLUpdaterIn(a *App, currentVersion, markerDir string, failure appupdate.LauncherFailure) {
	if currentVersion == "dev" {
		log.Printf("updater: disabled for dev build (version=%q)", currentVersion)
		return
	}
	configDir, ok := a.wslConfigDir()
	if !ok {
		log.Printf("updater: WSL self-update unavailable: %s is not set, so this backend was not started by the Windows launcher", wsldistro.AppDataEnv)
		return
	}
	if markerDir == "" {
		log.Printf("updater: WSL self-update disabled: no app data dir resolves for the install marker")
		return
	}
	if a.updater == nil {
		log.Printf("updater: WSL self-update disabled: updater service is unavailable")
		return
	}

	if err := a.updater.ConfigureWSL(appupdate.WSLConfig{
		CurrentVersion:  currentVersion,
		Arch:            runtime.GOARCH,
		StagingRoot:     configDir,
		MarkerDir:       markerDir,
		LauncherFailure: failure,
		Provider:        appupdate.Config{GitLab: a.gitlabReleaseClient},
	}); err != nil {
		log.Printf("updater: init failed: %v; in-app updates disabled", err)
		return
	}
	log.Printf("updater: configured (current version %s, staging root %s)", currentVersion, configDir)
}

// gitlabReleaseClient reads the GitLab release feed of a build that updates
// from a GitLab project, through this App's forge API transport and the
// token of the user's glab login for host. The transport is resolved per
// call: the updater is configured before Start builds a.git, and a Core
// without one answers gitops.ErrNoForgeAPI.
func (a *App) gitlabReleaseClient(host string) appupdate.GitLabClient {
	return appupdate.ForgeGitLab(func() (*forgeapi.Service, error) {
		if svc := a.gitCore().ForgeAPI(); svc != nil {
			return svc, nil
		}
		return nil, gitops.ErrNoForgeAPI
	})(host)
}

// ReportUnsuccessfulUpdate records the notice for an update from this
// version to `to` that the desktop's update record settled without
// applying. NotifyBootUpdateOutcome presents it.
func ReportUnsuccessfulUpdate(a *App, to, reason string) {
	if a.updater == nil {
		log.Printf("updater: the update to %s did not apply (%s); no updater service carries the notice", to, reason)
		return
	}
	a.updater.ReportUnsuccessfulUpdate(to, reason)
}

// RecordWSLBootUpdateOutcome records the verdict a WSL backend's boot
// reports on an update this backend handed the launcher
// (RecordBootUpdateOutcome): committed, or failed with the reason the
// launcher's record settled on when it names that update. Only the first
// boot after the update reports one. The launcher names a commit
// (updatingTo) on that boot alone, but passes a settled failure on every
// launch, so a failure is reported only while the install marker the
// handoff wrote names it; InitWSLUpdater reads and clears the marker, so
// call this after it. The launcher passes no update id, and its record does
// not say whether a failure was rolled back.
func RecordWSLBootUpdateOutcome(a *App, updatingTo string, failure appupdate.LauncherFailure) {
	RecordBootUpdateOutcome(a, wslBootUpdateOutcome(a, updatingTo, failure))
}

func wslBootUpdateOutcome(a *App, updatingTo string, failure appupdate.LauncherFailure) ServiceUpdateOutcome {
	if updatingTo != "" {
		return ServiceUpdateOutcome{Outcome: string(supervise.UpdateCommitted), Target: updatingTo}
	}
	markerTo, applied := a.updater.UpdateThisBootFollows()
	switch {
	case markerTo == "":
		return ServiceUpdateOutcome{}
	case applied:
		return ServiceUpdateOutcome{Outcome: string(supervise.UpdateCommitted), Target: markerTo}
	}
	outcome := ServiceUpdateOutcome{Outcome: string(supervise.UpdateFailed), Target: markerTo}
	if failure.To == markerTo {
		outcome.Reason = failure.Reason
	}
	return outcome
}

// NotifyBootUpdateOutcome announces, once, how the update this boot follows
// ended. A verdict RecordBootUpdateOutcome recorded goes out on
// service:update-outcome, for the remote client that asked for it, and as
// the outcome's notification on this computer's notifying screen and its
// paired phones. Without one, a boot-detected failure the updater noticed
// on its own (an unreadable record, an update that took the swap) is
// notified instead; never both, and a later call announces nothing. Called
// after Start returns, since the notification queue reads the settings and
// the store Start opens. The failure notice stays available through
// CheckForUpdate for the life of the process.
func NotifyBootUpdateOutcome(a *App) {
	notice := ""
	if a.updater != nil {
		notice = a.updater.ApplyFailure()
	}
	a.serviceUpdate.mu.Lock()
	outcome := a.serviceUpdate.bootOutcome
	if a.serviceUpdate.bootAnnounced || (outcome == nil && notice == "") {
		a.serviceUpdate.mu.Unlock()
		return
	}
	a.serviceUpdate.bootAnnounced = true
	a.serviceUpdate.bootOutcome = nil
	a.serviceUpdate.mu.Unlock()
	if outcome != nil {
		a.emit(serviceUpdateOutcomeChannel.With(*outcome))
		a.queueNotification(func() (notify.Notification, bool) {
			return serviceUpdateOutcomeNotification(*outcome, a.backendDisplayName())
		})
		return
	}
	a.queueNotification(func() (notify.Notification, bool) {
		// A fixed id, because there is exactly one of these per boot and a
		// second would be the same fact restated. Keep raw diagnostic details
		// on the admin update status surface rather than the threads:read feed.
		return notify.Notification{Send: notify.Send{
			ID:     "app-update-apply-failure",
			Kind:   notify.KindAppUpdate,
			Title:  "Update didn't apply",
			Body:   "The update did not apply. Check Settings for details.",
			Target: notify.Target{Kind: notify.TargetNone},
		}}, true
	})
}

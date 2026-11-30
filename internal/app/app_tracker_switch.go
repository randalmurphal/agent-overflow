package app

import "agent-overflow/internal/errorsx"

// trackersOffMessage is what a person or agent is told when an operation
// requires issue trackers while the experimental toggle is off.
const trackersOffMessage = "Issue trackers are turned off in Settings on this computer."

// errTrackersOff refuses tracker RPCs and MCP calls while issue trackers are off.
var errTrackersOff = errorsx.Public("trackers_disabled", trackersOffMessage, nil)

// trackersEnabled reports whether Jira, Tempo and Linear integrations are
// enabled on this computer.
func (a *App) trackersEnabled() bool {
	return a.currentSettings().IssueTrackersEnabled
}

// onTrackersSettingChanged reconciles the tracker service and activity
// recorder when issueTrackersEnabled changes.
func (a *App) onTrackersSettingChanged() {
	if a.trackers != nil {
		a.trackers.SyncEnabled()
	}
	if a.activity != nil {
		a.activity.Follow()
	}
}

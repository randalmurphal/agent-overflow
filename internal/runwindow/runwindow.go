// Package runwindow holds the bounds of the activityRunWindowRows setting:
// how many of a run's newest rows a page ships and a client keeps mounted.
// It imports nothing, so internal/settings (which validates the setting)
// and internal/store (which clamps the value riding a page request) share
// one definition without either importing the other.
package runwindow

// The floor keeps the tail window large enough to overfill a run's height
// cap; below it the clip would show blank space under the last mounted
// row. The ceiling is a DOM-cost guard: a run's mounted rows stay O(Max)
// however long the run is.
const (
	Min     = 10
	Max     = 200
	Default = 30
)

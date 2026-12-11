// Package runwindow holds the bounds of the activityRunWindowRows preference:
// how many of a run's newest rows a page ships and a client keeps mounted.
// It imports nothing, so internal/store (which clamps the value riding a page
// request), internal/app (which normalizes page requests), and constgen
// (which exports the same bounds to the frontend schema) share one definition.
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

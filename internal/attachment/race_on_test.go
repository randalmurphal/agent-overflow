//go:build race

package attachment

// raceEnabled reports a -race build, whose instrumentation allocates on
// paths that otherwise do not, so allocation budgets do not apply.
const raceEnabled = true

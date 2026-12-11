// Package diagenv names the opt-in diagnostic and isolated-boot
// environment variables, reads them for the packages that implement each
// one, and lists the passthrough the WSL-boundary launchers forward. It
// exists so the Windows launcher can reference the full set without
// importing those packages, and so every diagnostic switch the process
// reads is found through Value.
package diagenv

import "os"

const (
	// Pprof enables the loopback pprof listener
	// (internal/observability/pprofserve).
	Pprof = "AGENT_OVERFLOW_PPROF"

	// Debug enables provider-event debug logging: comma-separated topics,
	// "provider" or "all" (internal/logging NewProviderEventLogger).
	Debug = "AGENT_OVERFLOW_DEBUG"

	// RendererDiag makes the transport server send cross-origin
	// isolation headers (COOP/COEP/CORP) so the SPA runs
	// crossOriginIsolated and performance.measureUserAgentSpecificMemory
	// works in the renderer. Diagnostic mode only: COEP blocks
	// subresources that don't send CORP, so remote images in chat
	// markdown won't load while it is on.
	RendererDiag = "AGENT_OVERFLOW_RENDERER_DIAG"

	// HarnessRealBrowser lifts an isolated boot's fake-browser-engine pin
	// so the instance selects the real engine its deployment has
	// (docs/specs/embedded-browser.md §10: the manual real-engine gate).
	// Read only by the mocked boot modes, and refused there whenever the
	// soak autopilot is armed; every other boot ignores it entirely. It
	// crosses the WSL boundary because the Windows harness's backend runs
	// inside the distro (`make harness-wsl`) while the operator sets the
	// variable in a WSL shell on the other side of two WSLENV hops.
	HarnessRealBrowser = "AO_HARNESS_REAL_BROWSER"

	// HarnessOldPeer makes an isolated boot leave every thread-tools
	// generation out of its hello frame, so a paired computer calling it sees the
	// thread_unsupported refusal a build older than the agent thread
	// tools produces. Test isolation only: honored solely by a harness
	// boot, ignored by every other one, and the only way an end-to-end
	// test can stand up a destination that does not have the surface.
	HarnessOldPeer = "AO_HARNESS_OLD_THREAD_TOOLS_PEER"

	// HarnessOlderComputer makes an isolated boot answer as a computer on
	// v0.0.19: an App method added since answers method_not_found,
	// ArchiveThread and DeleteThread answer a success with null,
	// agent_owner_op is an unknown thread tools write call, so a paired
	// computer archiving or deleting a spawner whose worker is here names
	// this one as running an older version, its hello advertises
	// thread-tools.v1 without thread-tools.v2 and without
	// activity-runs.members-on-sight.v1, and it groups agent messages
	// and notifications by the absorbed rule whatever a request asks. Test isolation only:
	// honored solely by a harness boot, and the only way an end-to-end test
	// can stand up such a computer.
	HarnessOlderComputer = "AO_HARNESS_OLDER_COMPUTER"

	// HarnessHoldStartup holds a harness boot before App.Start until the
	// file it names exists. Meanwhile the backend serves the page and
	// answers its bootstrap with a starting report, which is how an
	// end-to-end test stands up a backend that is slow to start. Test
	// isolation only: honored solely by a harness boot.
	HarnessHoldStartup = "AO_HARNESS_HOLD_STARTUP"

	// HarnessTiming shortens deliberate product intervals for a harness
	// boot, so an end-to-end test does not wait out a cadence it is not
	// about: comma-separated name=duration entries such as
	// "pairing-probe=250ms,watermark=500ms". Test isolation only: honored
	// solely by a harness boot, which refuses to start on an unknown name,
	// a duration that is not positive, or one the timer's destination
	// cannot hold exactly (internal/boot/harness.go harnessTimers).
	HarnessTiming = "AO_HARNESS_TIMING"

	// HarnessProtocolVersion overrides the wire protocol version a harness
	// boot advertises in /healthz and hello frames and expects from paired
	// peers (positive integer). Test isolation only: honored solely by a
	// harness boot so end-to-end tests can exercise protocol mismatch in
	// both directions.
	HarnessProtocolVersion = "AO_HARNESS_PROTOCOL_VERSION"

	// HarnessPageProtocolVersion overrides the wire protocol version a
	// harness boot's SPA expects (served via Bootstrap.HarnessPageProtocolVersion).
	// Test isolation only: honored solely by a harness boot.
	HarnessPageProtocolVersion = "AO_HARNESS_PAGE_PROTOCOL_VERSION"

	// ShellOriginExtra names one additional page origin the transport
	// admits as the shell's, so an end-to-end test can serve the bundle
	// from an ephemeral port (internal/transport ShellOriginExtraEnv).
	// Test isolation only: nothing in a shipped build sets it.
	ShellOriginExtra = "AO_SHELL_ORIGIN_EXTRA"
)

// Value returns the process environment's value of name, one of the
// variables named here, or "" when it is unset.
func Value(name string) string {
	return os.Getenv(name)
}

// Passthrough lists every variable the launchers forward across the WSL
// boundary via WSLENV.
func Passthrough() []string {
	return []string{Pprof, RendererDiag, HarnessRealBrowser}
}

package keybindings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/atomicfile"
)

// Keybinding is the on-disk / over-the-wire shape of a single
// keybinding. `When` is an optional VS Code-style context expression
// (e.g. "!terminalFocus" or "terminalOpen && !approvalPending").
// `DefaultID` identifies the shipped default row that a user entry
// overrides, so multiple default chords can target the same command
// under the same context and still be rebound independently.
// `DefaultKey` is retained as a legacy fallback for configs written
// before stable IDs existed. The frontend validates key and when
// syntax; the backend persists the strings verbatim after checking
// required fields are present.
type Keybinding struct {
	Key        string `json:"key"`
	Command    string `json:"command"`
	When       string `json:"when,omitempty"`
	DefaultID  string `json:"defaultId,omitempty"`
	DefaultKey string `json:"defaultKey,omitempty"`
}

// Unbound is the persisted `Key` value meaning "this command is
// deliberately bound to nothing".
//
// Encoding choice — the empty string, not an extra boolean field and
// not a JSON null. `Key` already answers "which chord runs this
// command", so "no chord" belongs in that field: a second field could
// disagree with it, and a null would need a `*string` on the wire plus
// a matching frontend type for no extra expressiveness.
//
// An entry carrying Unbound is NOT the same as an absent entry. Absent
// means "no override — use the shipped default". Unbound means
// "suppress the shipped default": Merge lets it replace its default
// row exactly like a rebind does, so the effective list carries the
// row with no chord and the frontend compiles nothing dispatchable for
// it. That distinction is the whole point of the sentinel; without it
// a user cannot clear a default and have the clear survive a restart.
//
// Normalization — a whitespace-only Key expresses the same intent, so
// every entry crossing Update or Merge is trimmed onto this canonical
// form. Configs written before the sentinel existed cannot contain an
// accidental equivalent (Update rejected an empty key outright), but a
// hand-edited file can, and it means what it looks like.
const Unbound = ""

// IsUnbound reports whether b explicitly clears its chord rather than
// naming one.
func IsUnbound(b Keybinding) bool { return strings.TrimSpace(b.Key) == Unbound }

// FileName is the basename of the persisted user-override file inside
// the app's config dir.
const FileName = "keybindings.json"

// MaxCount caps the persisted user override list. Entries past the
// cap are dropped from the tail by Update.
const MaxCount = 256

// Defaults are returned when the config file is missing or malformed.
// User entries with DefaultID override that exact default row;
// entries with only DefaultKey use the legacy (command, when,
// original key) identity, and older entries without either field
// fall back to the first matching (command, when) default.
//
// The set is a curated subset of common editor / chat actions:
// entries that don't apply to agent-overflow (terminal.split,
// script.*.run, most editor.* commands) are omitted, and the
// command-palette / app-level actions this wave introduces are
// layered on top.
var Defaults = []Keybinding{
	// Keybinding-overhaul swap: mod+j / mod+k are reserved for the
	// sidebar visual selector (no DOM focus change). Terminal
	// toggle moves to mod+` (matches VS Code: open+focus when closed,
	// close when open), the sidebar search input moves to mod+/, and
	// the cheat sheet moves to mod+shift+? (Shift+/). The sidebar.focus-search
	// binding fires globally
	// (empty `when`) so it works from the composer, the review pane,
	// the terminal, etc.
	{Key: "mod+shift+k", Command: "palette.open", DefaultID: "palette.open"},
	{Key: "mod+/", Command: "sidebar.focus-search", DefaultID: "sidebar.focus-search"},
	{Key: "mod+`", Command: "terminal.toggle", DefaultID: "terminal.toggle"},
	{Key: "mod+j", Command: "sidebar.cursor.down", DefaultID: "sidebar.cursor.down"},
	{Key: "mod+k", Command: "sidebar.cursor.up", DefaultID: "sidebar.cursor.up"},
	{Key: "mod+enter", Command: "sidebar.cursor.open", When: "sidebarCursorActive && !anyModalOpen", DefaultID: "sidebar.cursor.open"},
	{Key: "mod+shift+enter", Command: "sidebar.cursor.openInNewPane", When: "sidebarCursorActive && !anyModalOpen", DefaultID: "sidebar.cursor.openInNewPane"},
	// mod+b collapses the sidebar to its rail and back — the editor
	// convention (VS Code, Zed) for exactly this. `!terminalFocus` for
	// the same reason mod+w carries it: off macOS `mod` is Ctrl, and
	// ctrl+b is tmux's default prefix, so a terminal-focused ctrl+b
	// must reach the PTY rather than move the app's furniture. The
	// command is editableReachable, so it still fires from the composer
	// and every other text field.
	{Key: "mod+b", Command: "sidebar.toggle", When: "!terminalFocus", DefaultID: "sidebar.toggle"},
	{Key: "mod+/", Command: "picker.toggleInput", When: "anyPickerOpen", DefaultID: "picker.toggleInput"},
	{Key: "mod+n", Command: "terminal.new", When: "terminalFocus", DefaultID: "terminal.new"},
	// terminal.refresh repaints a glitched terminal from inside it (PTY winsize
	// nudge → provider redraw, no visible xterm resize). alt+shift+r, NOT
	// mod+(shift+)r: the webview reserves Ctrl/Cmd+R and Ctrl/Cmd+Shift+R for
	// reload / force-reload (internal/uikeys), so those never reach the SPA.
	// Unlike terminal.new above, this one DOES fire from inside the xterm: it is
	// both editableReachable AND a member of the frontend TERMINAL_ESCAPE_COMMAND_IDS
	// set, so the chord escapes the focused terminal (like alt+shift+h/l) instead
	// of encoding to the PTY. The terminalFocus gate scopes it to that recovery press.
	{Key: "alt+shift+r", Command: "terminal.refresh", When: "terminalFocus", DefaultID: "terminal.refresh"},
	// NOTE: the `!terminalFocus`-gated chords below (mod+w → pane.close, the
	// thread.new family) must NOT fire from inside a focused xterm — ctrl-w in
	// particular has to reach the shell as werase. The gate only holds because
	// the keydown dispatcher reads terminalFocus FRESH per keypress; see
	// App.svelte handleGlobalKeydown for why a memoized read regressed it.
	//
	// mod+w intentionally has no terminalFocus twin (ctrl-w → werase). The twins
	// that do exist (mod+n → terminal.new above) are inert from inside the xterm
	// for a separate reason: terminal.new isn't editableReachable, so it can't
	// reach the editable xterm textarea and falls through to the shell.
	//
	// Pane navigation uses Option/Alt + h/l by default, not Option/Alt + arrow.
	// On macOS, Option+Arrow is word-motion in text fields; stealing it for pane
	// focus makes normal editing feel broken. The vim chords carry NO
	// terminalFocus gate so they drive pane focus/move even from inside a
	// terminal: TerminalBody's xterm key handler recognises un-gated bindings
	// for these pane-nav commands and lets them bubble to the app instead of
	// writing them to the PTY (writing them is what made alt+l run `ls`). Users
	// can still rebind these commands in Settings if they prefer arrow chords.
	{Key: "mod+n", Command: "thread.new", When: "!terminalFocus", DefaultID: "thread.new.primary"},
	{Key: "mod+shift+n", Command: "thread.newPane", When: "!terminalFocus", DefaultID: "thread.newPane"},
	// Uses the SHIFTED glyph `~`, not the bare backtick: on Chromium platforms
	// Ctrl/Cmd+Shift+` yields event.key="~", which the matcher compares
	// literally, so a `mod+shift+\`` binding would never fire there. On macOS
	// WebKit the layout's Cmd table strips Shift (Cmd+Shift+` arrives as
	// key="`"); the frontend matcher reconstructs the shifted glyph from
	// event.code for exactly that case (keybindingParser.ts,
	// macShiftedGlyphFromCode), so the `~` spelling works on both. UN-gated
	// (no !terminalFocus) so it opens a terminal pane from the composer AND from
	// inside a focused terminal: TerminalBody's xterm key handler lets it bubble
	// out via TERMINAL_ESCAPE_COMMAND_IDS, exactly like the alt+h/l vim pane-nav
	// chords. The command carries no `when`, so it also stays palette-runnable.
	{Key: "mod+shift+~", Command: "terminal.newPane", DefaultID: "terminal.newPane"},
	// Terminal tab management. All gated `terminalFocus` (they act on the focused
	// terminal surface) and members of the frontend TERMINAL_ESCAPE_COMMAND_IDS
	// set, so the chord escapes a focused xterm to run the app command instead of
	// being encoded to the PTY (same mechanism as terminal.refresh). New-tab/
	// close-tab use mod+shift (Cmd on macOS); tab-switching uses LITERAL ctrl+tab,
	// not mod+tab — mod+tab is Cmd+Tab on macOS (the OS app switcher), and ctrl+tab
	// is the cross-platform tab-cycle convention, distinct from plain Tab (shell
	// completion). terminal.clear (buffer + scrollback) is mod+shift+l rather
	// than VS Code's Cmd+K: off macOS ctrl+k is the shell's kill-line and mod+k
	// is the sidebar cursor here. Copy/paste and the font-zoom chords are
	// handled inside the xterm key handler (frontend terminalXterm.ts), not
	// here (platform split + native-clipboard access).
	{Key: "mod+shift+t", Command: "terminal.newTab", When: "terminalFocus", DefaultID: "terminal.newTab"},
	{Key: "mod+shift+w", Command: "terminal.closeTab", When: "terminalFocus", DefaultID: "terminal.closeTab"},
	{Key: "ctrl+tab", Command: "terminal.nextTab", When: "terminalFocus", DefaultID: "terminal.nextTab"},
	{Key: "ctrl+shift+tab", Command: "terminal.prevTab", When: "terminalFocus", DefaultID: "terminal.prevTab"},
	{Key: "mod+shift+l", Command: "terminal.clear", When: "terminalFocus", DefaultID: "terminal.clear"},
	{Key: "mod+shift+o", Command: "thread.new", When: "!terminalFocus", DefaultID: "thread.new.alternate"},
	{Key: "mod+w", Command: "pane.close", When: "!terminalFocus", DefaultID: "pane.close"},
	{Key: "alt+h", Command: "pane.focusLeft", DefaultID: "pane.focusLeft.vim"},
	{Key: "alt+l", Command: "pane.focusRight", DefaultID: "pane.focusRight.vim"},
	{Key: "alt+shift+h", Command: "pane.moveLeft", DefaultID: "pane.moveLeft.vim"},
	{Key: "alt+shift+l", Command: "pane.moveRight", DefaultID: "pane.moveRight.vim"},
	// Maximize the focused pane over the strip, or restore it. Joins the
	// alt+shift pane family; Enter for "enter this pane", as iTerm2's
	// Cmd+Shift+Enter maximizes a split. Un-gated like the pane-nav chords so
	// it escapes a focused terminal (TERMINAL_ESCAPE_COMMAND_IDS); the
	// command itself is inert under compact, which shows one pane already.
	{Key: "alt+shift+enter", Command: "pane.togglePromoted", DefaultID: "pane.togglePromoted"},
	// Collapsed sidebar rail navigation and jump-to-next-attention. Un-gated
	// like alt+h/l so they escape a focused terminal (TERMINAL_ESCAPE_COMMAND_IDS);
	// modal suppression lives on each command's `when`.
	{Key: "alt+j", Command: "sidebar.rail.next", DefaultID: "sidebar.rail.next"},
	{Key: "alt+k", Command: "sidebar.rail.previous", DefaultID: "sidebar.rail.previous"},
	{Key: "alt+a", Command: "thread.nextAttention", DefaultID: "thread.nextAttention"},
	// Direct rail-tile jump: Alt/Option+0 toggles the Assistants peek and
	// Alt/Option+1..9 toggle the visible rail projects in DOM order.
	// !terminalFocus leaves Alt+digit to readline and tmux inside terminals.
	{Key: "alt+0", Command: "sidebar.rail.jump.0", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.0"},
	{Key: "alt+1", Command: "sidebar.rail.jump.1", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.1"},
	{Key: "alt+2", Command: "sidebar.rail.jump.2", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.2"},
	{Key: "alt+3", Command: "sidebar.rail.jump.3", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.3"},
	{Key: "alt+4", Command: "sidebar.rail.jump.4", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.4"},
	{Key: "alt+5", Command: "sidebar.rail.jump.5", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.5"},
	{Key: "alt+6", Command: "sidebar.rail.jump.6", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.6"},
	{Key: "alt+7", Command: "sidebar.rail.jump.7", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.7"},
	{Key: "alt+8", Command: "sidebar.rail.jump.8", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.8"},
	{Key: "alt+9", Command: "sidebar.rail.jump.9", When: "!terminalFocus", DefaultID: "sidebar.rail.jump.9"},
	// Browser pane chrome, the desktop-browser chords, live only while the
	// browser pane is the focused pane: a chord pressed in the native page is
	// claimed by the engine (every chord with ctrl, meta or alt bound here is)
	// and replayed after the pane is focused (docs/architecture/browser-tools.md
	// § Keyboard). ctrl+tab is literal ctrl, as for terminal tabs: mod+tab is
	// the macOS app switcher. The app window binds mod+r to reloading the app
	// before the SPA sees it, and hands the chord to the SPA while this
	// binding applies (internal/uikeys PageChords), so mod+r reloads the page
	// from the pane's chrome as from inside the page; f5 is a second reload
	// chord.
	{Key: "mod+t", Command: "browser.newTab", When: "browserPaneFocused", DefaultID: "browser.newTab"},
	{Key: "mod+l", Command: "browser.focusAddress", When: "browserPaneFocused", DefaultID: "browser.focusAddress"},
	{Key: "mod+r", Command: "browser.reload", When: "browserPaneFocused", DefaultID: "browser.reload"},
	{Key: "f5", Command: "browser.reload", When: "browserPaneFocused", DefaultID: "browser.reload.f5"},
	{Key: "ctrl+tab", Command: "browser.nextTab", When: "browserPaneFocused", DefaultID: "browser.nextTab"},
	{Key: "ctrl+shift+tab", Command: "browser.prevTab", When: "browserPaneFocused", DefaultID: "browser.prevTab"},
	// Reopen the last closed tab. Shares mod+shift+t with terminal.newTab,
	// whose terminalFocus gate never holds while the browser pane is focused.
	{Key: "mod+shift+t", Command: "browser.reopenTab", When: "browserPaneFocused", DefaultID: "browser.reopenTab"},
	{Key: "mod+shift+g", Command: "diff.panel.toggle", When: "hasActiveThread && !terminalFocus", DefaultID: "diff.panel.toggle"},
	// mod+f opens the focused pane's find bar, matching the editor convention
	// where Ctrl+F finds in the current document and Ctrl+Shift+F
	// (search.messages) finds across everything. paneFindAvailable is false
	// for a pane with no find provider, so the chord falls through.
	{Key: "mod+f", Command: "find.in-pane", When: "paneFindAvailable && !terminalFocus", DefaultID: "find.in-pane"},
	{Key: "mod+,", Command: "settings.open", DefaultID: "settings.open"},
	// Esc closes the settings overlay. Position relative to thread.interrupt
	// below is not load-bearing: the two `when` expressions are mutually
	// exclusive (an open settings surface sets anyModalOpen, which
	// thread.interrupt negates), so at most one of them ever matches a press.
	{Key: "esc", Command: "settings.close", When: "settingsOpen", DefaultID: "settings.close"},
	{Key: "esc", Command: "thread.interrupt", When: "hasActiveThread && (turnActive || sendInFlight || hasPendingPrompt) && !anyModalOpen && !paneFindOpen", DefaultID: "thread.interrupt"},
	// Esc closes the focused pane's open find bar, from the bar, the
	// composer or the transcript, before it can interrupt a turn: interrupt
	// negates paneFindOpen, and this row sits after it because dispatch walks
	// the list in reverse. A modal surface owns the press (anyModalOpen).
	{Key: "esc", Command: "find.close", When: "paneFindOpen && !anyModalOpen", DefaultID: "find.close"},
	{Key: "mod+1", Command: "thread.jump.1", DefaultID: "thread.jump.1"},
	{Key: "mod+2", Command: "thread.jump.2", DefaultID: "thread.jump.2"},
	{Key: "mod+3", Command: "thread.jump.3", DefaultID: "thread.jump.3"},
	{Key: "mod+4", Command: "thread.jump.4", DefaultID: "thread.jump.4"},
	{Key: "mod+5", Command: "thread.jump.5", DefaultID: "thread.jump.5"},
	{Key: "mod+6", Command: "thread.jump.6", DefaultID: "thread.jump.6"},
	{Key: "mod+7", Command: "thread.jump.7", DefaultID: "thread.jump.7"},
	{Key: "mod+8", Command: "thread.jump.8", DefaultID: "thread.jump.8"},
	{Key: "mod+9", Command: "thread.jump.9", DefaultID: "thread.jump.9"},
	// Hold Mod and tap G to flip active Mod+1..9 jump targets to the current
	// group's threads or all visible groups; releasing Mod resets to top-level
	// front-burner pins. !terminalFocus keeps Ctrl+G reaching the shell/editor
	// inside a focused terminal.
	{Key: "mod+g", Command: "thread.jump.group", When: "!terminalFocus && !paletteOpen && !anyModalOpen", DefaultID: "thread.jump.group"},
	// Help + global message search — both open dialogs that trap
	// focus and close with Esc, so they don't need separate
	// `!terminalFocus` guards the way thread.new does.
	{Key: "mod+shift+?", Command: "help.keybindings", DefaultID: "help.keybindings"},
	{Key: "mod+shift+f", Command: "search.messages", DefaultID: "search.messages"},
	// mod+p opens the unified thread picker — fuzzy-jump across
	// every project's threads. Like mod+shift+f this traps focus +
	// closes on Esc so no `!terminalFocus` guard is needed.
	{Key: "mod+p", Command: "thread.search", DefaultID: "thread.search"},
	// The account switcher is the same shape: a focus-trapping modal
	// that closes on Esc, so it needs no `!terminalFocus` guard either.
	// U = usage/accounts; mod+shift+a is taken by composer.picker.access.
	{Key: "mod+shift+u", Command: "provider.switchAccount", DefaultID: "provider.switchAccount"},
	// Composer toolbar pickers. Each chord opens the menu; pressing
	// the same chord while the menu is open closes it (toggle).
	{Key: "mod+shift+m", Command: "composer.picker.model", When: "hasActiveThread && !anyModalOpen", DefaultID: "composer.picker.model"},
	{Key: "mod+shift+e", Command: "composer.picker.effort", When: "hasActiveThread && !anyModalOpen", DefaultID: "composer.picker.effort"},
	{Key: "mod+shift+a", Command: "composer.picker.access", When: "hasActiveThread && !anyModalOpen", DefaultID: "composer.picker.access"},
	{Key: "mod+shift+b", Command: "composer.picker.branch", When: "hasActiveThread && !anyModalOpen", DefaultID: "composer.picker.branch"},
	// Thread options popover (Mode, Access, MCP, Plan sidebar). Spelled with the
	// shifted glyph `<` (mod+shift+, on US keyboards) so Chromium and WKWebView
	// match identically — same convention as mod+shift+>, mod+shift+? and mod+shift+~.
	{Key: "mod+shift+<", Command: "composer.picker.options", When: "hasActiveThread && !anyModalOpen", DefaultID: "composer.picker.options"},
	// Dictation starts and stops in the focused pane's composer; it never
	// sends. Space, because every free mod+shift letter is claimed above or
	// by the shell.
	{Key: "mod+shift+space", Command: "composer.dictate", When: "hasActiveThread && threadsOperate && !anyModalOpen", DefaultID: "composer.dictate"},
	// Pauses or resumes whatever reply is being read aloud, wherever it
	// is: the reply may have scrolled away or be in another pane.
	// Un-gated, like the sound mute below: it only touches this screen's
	// audio.
	{Key: "mod+shift+>", Command: "readAloud.toggle", DefaultID: "readAloud.toggle"},
	// Quick mute for notification sounds on THIS screen
	// (notificationSoundsEnabled is device tier: notifications still
	// appear, they just stop making noise here). Un-gated, because the
	// press that silences the machine happens mid-sentence in the
	// composer and from a view-only device just the same.
	//
	// NOT mod+shift+m — that is composer.picker.model above, and a
	// later un-gated row would shadow it for every active thread
	// (dispatch walks the resolved list in reverse). The free mod+shift
	// letters left are the ones the shell already claims (mod+shift+r is
	// the webview force-reload in internal/uikeys; i/j/c open devtools),
	// so this joins the alt+shift family that alt+shift+r and the
	// alt+shift+h/l pane moves already use for exactly that reason, and
	// keeps the m-for-mute mnemonic.
	{Key: "alt+shift+m", Command: "sound.toggleMute", DefaultID: "sound.toggleMute"},
	// shift+tab cycles the active thread between chat and plan
	// (frontend/src/lib/utils/modeCycle.ts). The `when` expression keeps
	// the chord inert while the palette or any modal has focus so
	// Shift+Tab's default "focus prev" behaviour still wins inside those
	// surfaces.
	{Key: "shift+tab", Command: "mode.cycle", When: "hasActiveThread && !paletteOpen && !anyModalOpen", DefaultID: "mode.cycle"},
	// Workflows pane (docs/specs/workflows-system-ui/UI-SPEC.md §8).
	// Every chord is gated on the workflows pane holding focus, so the bare
	// letters and digits below are inert everywhere else; the SPA additionally
	// suppresses them while a text field has focus (App.svelte's
	// editable-target check), which is what lets `a` stay "primary action" on
	// the surface and "the letter a" in the answer box. `esc` sits AFTER
	// thread.interrupt because dispatch walks the resolved list in reverse —
	// the pane must consume Escape before a background turn does — and is live
	// only while a detail step is open, so at home Escape and the phone's Back
	// pass through.
	{Key: "mod+shift+w", Command: "workflows.toggle", DefaultID: "workflows.toggle"},
	{Key: "esc", Command: "workflows.escape", When: "workflowsPaneFocused && toolDetailOpen", DefaultID: "workflows.escape"},
	// The Pull requests pane: the same shape, its own flag.
	{Key: "mod+shift+p", Command: "pulls.toggle", DefaultID: "pulls.toggle"},
	{Key: "esc", Command: "pulls.escape", When: "pullsPaneFocused && toolDetailOpen", DefaultID: "pulls.escape"},
	// The Issues pane: Escape steps back out of an open ticket.
	{Key: "esc", Command: "issues.escape", When: "issuesPaneFocused && toolDetailOpen", DefaultID: "issues.escape"},
	{Key: "backspace", Command: "workflows.back", When: "workflowsRunDetail", DefaultID: "workflows.back"},
	{Key: "j", Command: "workflows.sweep.next", When: "workflowsRunDetail", DefaultID: "workflows.sweep.next"},
	{Key: "arrowdown", Command: "workflows.sweep.next", When: "workflowsRunDetail", DefaultID: "workflows.sweep.next.down"},
	{Key: "arrowright", Command: "workflows.sweep.next", When: "workflowsRunDetail", DefaultID: "workflows.sweep.next.right"},
	{Key: "k", Command: "workflows.sweep.prev", When: "workflowsRunDetail", DefaultID: "workflows.sweep.prev"},
	{Key: "arrowup", Command: "workflows.sweep.prev", When: "workflowsRunDetail", DefaultID: "workflows.sweep.prev.up"},
	{Key: "arrowleft", Command: "workflows.sweep.prev", When: "workflowsRunDetail", DefaultID: "workflows.sweep.prev.left"},
	{Key: "a", Command: "workflows.action.primary", When: "workflowsRunDetail", DefaultID: "workflows.action.primary"},
	{Key: "r", Command: "workflows.action.reject", When: "workflowsRunDetail", DefaultID: "workflows.action.reject"},
	{Key: "t", Command: "workflows.action.thread", When: "workflowsRunDetail", DefaultID: "workflows.action.thread"},
	{Key: "u", Command: "workflows.action.retry-units", When: "workflowsRunDetail", DefaultID: "workflows.action.retry-units"},
	{Key: "enter", Command: "workflows.action.enter", When: "workflowsRunDetail", DefaultID: "workflows.action.enter"},
	// UI-SPEC §8 also lists 1–9 for "pick + send the nth suggested answer".
	// The phase envelope (internal/workflow/def/envelope.go) carries a single
	// `question` string and forbids outputs on a question status, so there is
	// no suggested-answer list to pick from; binding the digits would ship dead
	// keys. They land the day the envelope grows the field.
}

// Service owns the persisted user-override file and serializes
// Get/Update/Reset against it under a private mutex.
type Service struct {
	mu   sync.Mutex
	path string
}

// New returns a Service that reads / writes <configDir>/<FileName>.
// When configDir is empty it falls back to ~/.agent-overflow/ so
// early-boot callers can still write keybindings if the OS config
// directory failed to resolve. Returns an error only when neither
// path is available (HOME unset).
func New(configDir string) (*Service, error) {
	if configDir != "" {
		return &Service{path: filepath.Join(configDir, FileName)}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("keybindings: cannot determine home directory: %w", err)
	}
	return &Service{path: filepath.Join(home, ".agent-overflow", FileName)}, nil
}

// Path returns the absolute config-file path. Exposed for tests and
// for the rare callsite that wants to surface the location to the
// user.
func (s *Service) Path() string { return s.path }

// LoadResult is everything Get has to say: the effective bindings and,
// when the user's override file existed but could not be read, why.
//
// Deliberately one value instead of a ([]Keybinding, error) pair. Both
// halves are non-nil together in the failure case — the bindings are
// always usable (Defaults, plus whatever was readable) and the error
// only reports that the user file was not — and a pair in that shape
// invites the reflexive `if err != nil { return }` that throws a
// perfectly good binding list away. Here the failure IS data: it
// travels to the frontend beside the bindings and renders as
// user-facing state instead of being dropped on the floor.
type LoadResult struct {
	Bindings  []Keybinding `json:"bindings"`
	LoadError string       `json:"loadError,omitempty"`
}

// Get returns the effective keybindings: Defaults with any user
// overrides layered on top.
//
// A user file that cannot be read (missing permissions, malformed
// JSON) does not hide the bindings — Defaults come back and the reason
// rides along in LoadError, because the next Update overwrites that
// file and the user deserves to know before it happens. A file that is
// simply absent is not an error: absence is a fresh install.
//
// Per-entry validation is NOT done here. The frontend owns chord and
// `when` syntax (see the responsibility boundary in AGENTS.md) and
// reports those rows as configuration issues; this layer only reports
// whether the file as a whole was readable.
func (s *Service) Get() LoadResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	user, err := readFile(s.path)
	result := LoadResult{Bindings: Merge(Defaults, user)}
	if err != nil {
		result.LoadError = err.Error()
	}
	return result
}

// Update replaces the user keybindings file. The config is capped at
// MaxCount entries; entries past the cap are dropped from the tail.
// An empty command is always an error. An empty key is the Unbound
// sentinel and is accepted only when the entry names the default row
// it clears — see the per-branch reasoning below. Keys are persisted
// trimmed so the sentinel has exactly one spelling on disk.
func (s *Service) Update(bindings []Keybinding) error {
	if len(bindings) > MaxCount {
		bindings = bindings[:MaxCount]
	}
	normalized := make([]Keybinding, 0, len(bindings))
	for i, b := range bindings {
		b.Key = strings.TrimSpace(b.Key)
		if strings.TrimSpace(b.Command) == "" {
			return fmt.Errorf("keybinding %d: command is empty", i)
		}
		if b.Key == Unbound {
			// Deliberate acceptance, not a fallthrough: this is a user
			// clearing a shipped default. Clearing is only meaningful as
			// an override of a specific default row, and every row the UI
			// can clear carries that identity (Merge stamps DefaultID and
			// DefaultKey on everything it emits). An empty key with no
			// identity is a caller that dropped the chord, not a user who
			// cleared one — refuse it rather than silently unbinding
			// whatever (command, when) happens to match first.
			if b.DefaultID == "" && b.DefaultKey == "" {
				return fmt.Errorf(
					"keybinding %d (%s): key is empty and the entry names no default binding to clear",
					i, b.Command,
				)
			}
		}
		normalized = append(normalized, b)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return writeFile(s.path, normalized)
}

// Reset deletes the user file so Get returns Defaults. Reset on a
// missing file is a no-op (returns nil), so callers can treat the
// "revert to defaults" button as idempotent.
func (s *Service) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reset keybindings: %w", err)
	}
	return nil
}

// readFile loads the user config. Missing file returns (nil, nil).
// A malformed JSON file returns (nil, error) so callers can decide
// whether to surface it.
func readFile(path string) ([]Keybinding, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read keybindings: %w", err)
	}
	if err := appdirs.ChmodSensitiveFile(path); err != nil {
		return nil, fmt.Errorf("repair keybindings permissions: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	var parsed []Keybinding
	if err := json.Unmarshal(data, &parsed); err != nil {
		// Named with the path because this string reaches the user via
		// LoadResult.LoadError, and their next move is to go rescue that
		// exact file before Settings overwrites it. The read/chmod errors
		// above already carry the path from the os package.
		return nil, fmt.Errorf("parse keybindings %s: %w", path, err)
	}
	return parsed, nil
}

// writeFile writes a pretty-printed JSON array atomically, so a crash
// mid-write cannot corrupt the user's config.
func writeFile(path string, bindings []Keybinding) error {
	if err := appdirs.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("create keybindings dir: %w", err)
	}
	data, err := json.MarshalIndent(bindings, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal keybindings: %w", err)
	}
	data = append(data, '\n')
	if err := atomicfile.Write(path, data); err != nil {
		return fmt.Errorf("write keybindings: %w", err)
	}
	return nil
}

// normalizeUserEntries canonicalises a user override list before it is
// merged or written: `Key` is trimmed, so a whitespace-only chord from
// a hand-edited file collapses onto the Unbound sentinel instead of
// reaching the frontend as an unparseable chord, and an override of a
// renamed default takes its current identity (defaultRenames). An
// override migrated that way yields to one stored for the current
// identity of the same default row, whatever their order, so the result
// is stable across loads. Copies — the caller's slice is never mutated.
func normalizeUserEntries(defaults, user []Keybinding) []Keybinding {
	out := make([]Keybinding, 0, len(user))
	migrated := make([]bool, 0, len(user))
	current := make(map[string]bool, len(user))
	for _, u := range user {
		u.Key = strings.TrimSpace(u.Key)
		next := renamed(u)
		moved := next != u
		if row := targetDefaultID(defaults, next); row != "" && !moved {
			current[row] = true
		}
		out = append(out, next)
		migrated = append(migrated, moved)
	}
	kept := out[:0]
	for i, u := range out {
		if migrated[i] && current[targetDefaultID(defaults, u)] {
			continue
		}
		kept = append(kept, u)
	}
	return kept
}

// targetDefaultID is the id of the default row an override replaces, by
// the identity Merge matches it with; "" when it replaces none.
func targetDefaultID(defaults []Keybinding, u Keybinding) string {
	for _, d := range defaults {
		switch {
		case u.DefaultID != "":
			if d.DefaultID == u.DefaultID {
				return d.DefaultID
			}
		case u.DefaultKey != "":
			if d.Command == u.Command && d.When == u.When && d.Key == u.DefaultKey {
				return d.DefaultID
			}
		case d.Command == u.Command && d.When == u.When:
			return d.DefaultID
		}
	}
	return ""
}

// defaultRename records a shipped row whose command, default id or `when`
// changed. A stored override names its default by id, by (command, when,
// key) or by (command, when), so each old value maps onto the new one at
// load, before defaults merge: a custom chord and an explicit unbinding
// stay on the row they were chosen for.
type defaultRename struct {
	oldCommand, oldDefaultID, oldWhen string
	command, defaultID, when          string
}

var defaultRenames = []defaultRename{
	{
		oldCommand: "search.in-thread", oldDefaultID: "search.in-thread", oldWhen: "hasActiveThread && !terminalFocus",
		command: "find.in-pane", defaultID: "find.in-pane", when: "paneFindAvailable && !terminalFocus",
	},
	{
		oldCommand: "thread.interrupt", oldDefaultID: "thread.interrupt", oldWhen: "hasActiveThread && (turnActive || sendInFlight || hasPendingPrompt) && !anyModalOpen",
		command: "thread.interrupt", defaultID: "thread.interrupt", when: "hasActiveThread && (turnActive || sendInFlight || hasPendingPrompt) && !anyModalOpen && !paneFindOpen",
	},
}

// DefaultIDRenames maps each renamed default id to its current id, for a
// store that keeps overrides by default id alone (the phone's).
func DefaultIDRenames() map[string]string {
	out := make(map[string]string, len(defaultRenames))
	for _, r := range defaultRenames {
		if r.oldDefaultID != r.defaultID {
			out[r.oldDefaultID] = r.defaultID
		}
	}
	return out
}

// renamed maps a stored override of a renamed default onto its current
// identity. The entry's `when` changes only when it is the shipped one.
func renamed(u Keybinding) Keybinding {
	for _, r := range defaultRenames {
		if u.Command != r.oldCommand || (u.DefaultID != "" && u.DefaultID != r.oldDefaultID) {
			continue
		}
		u.Command = r.command
		if u.DefaultID != "" {
			u.DefaultID = r.defaultID
		}
		if u.When == r.oldWhen {
			u.When = r.when
		}
		return u
	}
	return u
}

// Merge applies user overrides over defaults.
//
// User entries with DefaultID replace that shipped row and are
// emitted after defaults so runtime reverse-dispatch gives user
// overrides precedence. Entries with only DefaultKey use the legacy
// command/context/original-key identity. Older entries without
// either field replace the first matching command/context default.
//
// An Unbound user entry (empty Key) participates exactly like a
// rebind: it replaces the default row it identifies, so the merged
// list carries that row with no chord and the shipped chord is gone.
// One asymmetry — an Unbound entry that matches NO default row is
// dropped instead of appended. A rebind that matches nothing is an
// extra binding the user wanted; a clear that matches nothing silences
// nothing (the default it named is gone from this release), so keeping
// it would only render a chordless ghost row nothing can restore.
func Merge(defaults, user []Keybinding) []Keybinding {
	user = normalizeUserEntries(defaults, user)
	type defaultID string
	type defaultKey struct{ command, when, originalKey string }
	type legacyKey struct{ command, when string }
	type userOrderEntry struct {
		kind       string
		defaultID  defaultID
		defaultKey defaultKey
		legacyKey  legacyKey
	}

	userByID := make(map[defaultID]Keybinding, len(user))
	userByDefault := make(map[defaultKey]Keybinding, len(user))
	userByLegacy := make(map[legacyKey]Keybinding, len(user))
	userOrder := make([]userOrderEntry, 0, len(user))

	for _, u := range user {
		if u.DefaultID != "" {
			k := defaultID(u.DefaultID)
			if _, seen := userByID[k]; !seen {
				userOrder = append(userOrder, userOrderEntry{kind: "id", defaultID: k})
			}
			userByID[k] = u
			continue
		}

		if u.DefaultKey != "" {
			k := defaultKey{command: u.Command, when: u.When, originalKey: u.DefaultKey}
			if _, seen := userByDefault[k]; !seen {
				userOrder = append(userOrder, userOrderEntry{kind: "key", defaultKey: k})
			}
			userByDefault[k] = u
			continue
		}

		k := legacyKey{command: u.Command, when: u.When}
		if _, seen := userByLegacy[k]; !seen {
			userOrder = append(userOrder, userOrderEntry{kind: "legacy", legacyKey: k})
		}
		userByLegacy[k] = u
	}

	out := make([]Keybinding, 0, len(defaults)+len(user))
	overrides := make([]Keybinding, 0, len(user))
	for _, d := range defaults {
		if d.DefaultID != "" {
			id := defaultID(d.DefaultID)
			if u, ok := userByID[id]; ok {
				overrides = append(overrides, withDefaultIdentity(u, d))
				delete(userByID, id)
				continue
			}
		}

		dk := defaultKey{command: d.Command, when: d.When, originalKey: d.Key}
		if u, ok := userByDefault[dk]; ok {
			overrides = append(overrides, withDefaultIdentity(u, d))
			delete(userByDefault, dk)
			continue
		}

		lk := legacyKey{command: d.Command, when: d.When}
		if u, ok := userByLegacy[lk]; ok {
			overrides = append(overrides, withDefaultIdentity(u, d))
			delete(userByLegacy, lk)
			continue
		}

		out = append(out, withDefaultIdentity(d, d))
	}
	out = append(out, overrides...)

	// Append remaining user entries — the ones that matched no default —
	// in their original order. Unbound leftovers are dropped here (see the
	// doc comment): they name a default that no longer exists.
	for _, entry := range userOrder {
		var u Keybinding
		var ok bool
		switch entry.kind {
		case "id":
			u, ok = userByID[entry.defaultID]
			delete(userByID, entry.defaultID)
		case "key":
			u, ok = userByDefault[entry.defaultKey]
			delete(userByDefault, entry.defaultKey)
		case "legacy":
			u, ok = userByLegacy[entry.legacyKey]
			delete(userByLegacy, entry.legacyKey)
		}
		if !ok || IsUnbound(u) {
			continue
		}
		out = append(out, u)
	}

	return out
}

func withDefaultIdentity(binding, defaultBinding Keybinding) Keybinding {
	binding.DefaultID = defaultBinding.DefaultID
	binding.DefaultKey = defaultBinding.Key
	return binding
}

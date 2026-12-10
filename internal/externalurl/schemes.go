package externalurl

import "strings"

// deniedSchemes are the URL schemes an opener never hands to the OS: script
// and document URLs the host browser would evaluate, and Windows protocol
// handlers with remote-code-execution history. Every other registered scheme
// (mailto, tel, vscode, obsidian, slack, ...) is the user's to open.
//
// The frontend renders links from the same list, which internal/constgen
// generates into frontend/src/lib/generated/linkConstants.ts.
var deniedSchemes = map[string]struct{}{
	// Script and document URLs the webview would evaluate itself.
	"javascript": {},
	"vbscript":   {},
	"data":       {},
	"blob":       {},
	"about":      {},
	// Java archive protocol handler.
	"jar": {},
	// Windows protocol handlers with remote-code-execution history
	// (Follina, App Installer, Office URI handlers, HTML Help / MHTML chains).
	"ms-msdt":         {},
	"search-ms":       {},
	"ms-officecmd":    {},
	"ms-cxh":          {},
	"ms-cxh-full":     {},
	"ms-appinstaller": {},
	"ms-word":         {},
	"ms-excel":        {},
	"ms-powerpoint":   {},
	"ms-visio":        {},
	"ms-access":       {},
	"ms-project":      {},
	"ms-publisher":    {},
	"ms-spd":          {},
	"ms-infopath":     {},
	"ms-hta":          {},
	"mhtml":           {},
	"ms-its":          {},
	"its":             {},
	"mk":              {},
	// The app's own scheme: real path links never leave the webview. They
	// carry a per-page nonce and are admitted by explicit prefix; a bare one
	// in model text is a forgery.
	"agent-overflow": {},
}

// fileScheme is refused by the opener for its own reason: on Windows the
// shell opener executes a file URL's target. Files open through the editor
// gate (internal/editor.ResolvePath), never through here.
const fileScheme = "file"

// SchemeOpenable reports whether a URL with this scheme may be handed to
// the OS opener. A one-letter scheme is a Windows drive path, not a URL.
func SchemeOpenable(scheme string) bool {
	scheme = strings.ToLower(scheme)
	if len(scheme) <= 1 || scheme == fileScheme {
		return false
	}
	_, denied := deniedSchemes[scheme]
	return !denied
}

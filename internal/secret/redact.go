package secret

import (
	"net/url"
	"regexp"
	"strings"
)

// RedactError answers err's message with token, raw or query-escaped as a
// URL carries it, replaced by Redacted, so the message can be logged. A nil
// error answers "unknown error"; an empty token redacts nothing.
func RedactError(err error, token string) string {
	if err == nil {
		return "unknown error"
	}
	message := err.Error()
	if token == "" {
		return message
	}
	message = strings.ReplaceAll(message, token, Redacted)
	return strings.ReplaceAll(message, url.QueryEscape(token), Redacted)
}

// Text a remote computer or command wrote can echo an invitation, a sign-in
// link or a credential. ScrubText keeps its words and drops those: every URL
// keeps only its scheme and host (no userinfo, path, query or fragment), and
// credential assignments, authorization headers and long opaque tokens are
// replaced by Redacted. Use it before such text is logged, emitted or shown.
func ScrubText(text string) string {
	text = scrubURL.ReplaceAllString(text, "$1://$2/…")
	text = scrubAssignment.ReplaceAllString(text, "$1$2"+Redacted)
	text = scrubAuthorization.ReplaceAllString(text, "$1 "+Redacted)
	return scrubOpaque.ReplaceAllString(text, Redacted)
}

var (
	// The userinfo group is matched and dropped; the host is kept.
	scrubURL           = regexp.MustCompile(`(?i)\b(https?|wss?)://(?:[^\s/?#"'<>@]*@)?([^\s/?#"'<>@]+)[^\s"'<>]*`)
	scrubAssignment    = regexp.MustCompile(`(?i)\b(pair|token|ticket|password|passwd|secret|key|t)([=:]\s*)[^\s"'&]+`)
	scrubAuthorization = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[^\s"']+`)
	scrubOpaque        = regexp.MustCompile(`[A-Za-z0-9_\-+]{32,}={0,2}`)
)

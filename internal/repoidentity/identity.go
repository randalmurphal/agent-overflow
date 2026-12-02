// Package repoidentity parses transient Git origins, compares verified forge
// IDs, and removes repository URLs from diagnostics. It performs no I/O.
package repoidentity

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var scpRemote = regexp.MustCompile(`^(?:[^@/\\]+@)?([^:/\\]{2,}):([^\\]+)$`)

// SafeRemote removes authentication and parameters for local origin parsing.
// Its result is transient and must not enter project persistence or transport.
func SafeRemote(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.ContainsAny(s, "\r\n\x00") {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Opaque != "" {
			return ""
		}
		u.User = nil
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		u.RawFragment = ""
		return u.String()
	}
	if m := scpRemote.FindStringSubmatch(s); m != nil {
		// SSH usernames are authentication details, not repository identity.
		prefix := ""
		if strings.HasPrefix(s, "git@") {
			prefix = "git@"
		}
		return prefix + m[1] + ":" + strings.SplitN(strings.SplitN(m[2], "?", 2)[0], "#", 2)[0]
	}
	return s
}

// Origin is a normalized network Git remote: its canonical web authority
// (lowercase hostname, bracketed for IPv6, with any non-default HTTP(S) port
// preserved and any SSH/Git transport port dropped) and its trimmed repository
// path without a trailing .git suffix.
type Origin struct {
	Host  string
	Path  string
	IsSSH bool
}

// ParseOrigin normalizes supported network remote spellings into their web
// authority and repository path. GitHub's documented SSH-over-443 endpoint
// (ssh.github.com) maps to github.com; path case is folded for GitHub Cloud
// hosts (github.com and single-label *.ghe.com) and retained elsewhere.
func ParseOrigin(raw string) (Origin, bool) {
	s := SafeRemote(raw)
	if s == "" {
		return Origin{}, false
	}
	var host, path string
	var isSSH bool
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Scheme == "file" || u.Host == "" {
			return Origin{}, false
		}
		scheme := strings.ToLower(u.Scheme)
		name := strings.ToLower(u.Hostname())
		if name == "" {
			return Origin{}, false
		}
		if strings.Contains(name, ":") {
			name = "[" + name + "]"
		}
		switch scheme {
		case "https", "http":
			h, ok := webAuthority(scheme, name, u.Port())
			if !ok {
				return Origin{}, false
			}
			host = h
		case "ssh":
			isSSH = true
			host = name
			if host == "ssh.github.com" {
				host = "github.com"
			}
		default:
			host = name
		}
		path = u.EscapedPath()
	} else if m := scpRemote.FindStringSubmatch(s); m != nil {
		isSSH = true
		host = strings.ToLower(m[1])
		if host == "ssh.github.com" {
			host = "github.com"
		}
		path = m[2]
	} else {
		return Origin{}, false
	}
	path = strings.Trim(path, "/")
	if strings.HasSuffix(strings.ToLower(path), ".git") {
		path = path[:len(path)-4]
	}
	if host == "github.com" || isGitHubTenancyHost(host) {
		path = strings.ToLower(path)
	}
	if host == "" || path == "" {
		return Origin{}, false
	}
	return Origin{Host: host, Path: path, IsSSH: isSSH}, true
}

func webAuthority(scheme, host, port string) (string, bool) {
	if port == "" {
		return host, true
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return "", false
	}
	if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
		return host, true
	}
	return host + ":" + strconv.Itoa(n), true
}

func isGitHubTenancyHost(host string) bool {
	const suffix = ".ghe.com"
	if !strings.HasSuffix(host, suffix) || len(host) <= len(suffix) {
		return false
	}
	label := host[:len(host)-len(suffix)]
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// Locator normalizes supported network remote spellings as "<host>/<path>".
func Locator(raw string) string {
	origin, ok := ParseOrigin(raw)
	if !ok {
		return ""
	}
	return origin.Host + "/" + origin.Path
}

// Matches accepts only a forge-verified repository identity.
func Matches(a, b string) bool { return a != "" && a == b }

var scpInText = regexp.MustCompile(`(?i)(?:[^\s<>"@/]+@)?[a-z0-9][a-z0-9._-]+:[^\s<>"]+`)

var remoteInText = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s<>"]+`)

// RedactText handles remote URLs embedded in Git errors before persistence.
func RedactText(text string) string {
	redact := func(raw string) string {
		// Apostrophes are legal in userinfo. Keep them inside the match so a
		// quoted password cannot leave its suffix outside the redacted URL.
		// Only the quotes around the whole remote, and the colon git puts
		// after the closing one, stay. An scp-style match begins at the
		// opening quote; a URL match begins at its scheme.
		coordinate := strings.TrimRight(raw, "':")
		opening := len(raw) - len(strings.TrimLeft(raw, "'"))
		return raw[:opening] + "[remote]" + raw[len(coordinate):]
	}
	return scpInText.ReplaceAllStringFunc(remoteInText.ReplaceAllStringFunc(text, redact), redact)
}

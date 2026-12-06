package forgeapi

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// NormalizeHostAuthority parses a configured forge host value into canonical
// URL.Host form (lowercase, IPv6 bracketed, default scheme port omitted).
// When allowScheme is true, http(s):// URLs with empty or "/" path are also
// accepted. Userinfo, non-empty paths, queries, fragments, empty ports,
// bracketed non-IPv6 names and whitespace are always rejected.
func NormalizeHostAuthority(raw string, allowScheme bool) (string, bool) {
	_, host, ok := parseHostAuthority(raw, allowScheme, "https")
	return host, ok
}

// parseHostAuthority is the shared parser for NormalizeHostAuthority and
// credential-scoping checks. defaultScheme is used to decide which default
// port to omit when raw has no explicit scheme; explicitScheme reports the
// scheme present in raw, or "" when raw omitted one.
func parseHostAuthority(raw string, allowScheme bool, defaultScheme string) (explicitScheme, host string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n?#@\\") {
		return "", "", false
	}
	scheme := defaultScheme
	if scheme == "" {
		scheme = "https"
	}
	if strings.Contains(s, "://") {
		if !allowScheme {
			return "", "", false
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", "", false
		}
		if u.Path != "" && u.Path != "/" {
			return "", "", false
		}
		scheme = strings.ToLower(u.Scheme)
		if scheme != "https" && scheme != "http" {
			return "", "", false
		}
		explicitScheme = scheme
		s = u.Host
	} else if strings.Contains(s, "/") {
		return "", "", false
	}
	// Reject an empty trailing port ("host:" or "[::1]:") that url.Parse
	// would silently accept with u.Port() == "".
	if strings.HasSuffix(s, ":") {
		return "", "", false
	}
	bracketed := strings.HasPrefix(s, "[") || strings.Contains(s, "]")
	u, err := url.Parse(scheme + "://" + s + "/")
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	name := strings.ToLower(u.Hostname())
	if name == "" {
		return "", "", false
	}
	if bracketed {
		addr, err := netip.ParseAddr(name)
		if err != nil || !addr.Is6() {
			return "", "", false
		}
	}
	if strings.Contains(name, ":") {
		name = "[" + name + "]"
	}
	port := u.Port()
	if port == "" {
		return explicitScheme, name, true
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return "", "", false
	}
	if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
		return explicitScheme, name, true
	}
	return explicitScheme, name + ":" + strconv.Itoa(n), true
}

// EnvGitLabHost resolves glab's host selector in glab's documented precedence
// order: GITLAB_HOST, then GITLAB_URI, then GL_HOST. set reports whether any
// variable was non-empty; when set is true and the value is not a valid host
// authority, host is empty so callers fail closed instead of falling back to
// gitlab.com.
func EnvGitLabHost(getenv func(string) string) (host string, set bool) {
	_, host, set = envGitLabHostEndpoint(getenv, "https")
	return host, set
}

func envGitLabHostEndpoint(getenv func(string) string, defaultScheme string) (explicitScheme, host string, set bool) {
	var raw string
	for _, key := range []string{"GITLAB_HOST", "GITLAB_URI", "GL_HOST"} {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			raw = v
			break
		}
	}
	if raw == "" {
		return "", "", false
	}
	explicitScheme, h, ok := parseHostAuthority(raw, true, defaultScheme)
	if !ok {
		return "", "", true
	}
	return explicitScheme, h, true
}

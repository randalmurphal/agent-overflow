package forgeapi

import "strings"

const gheTenancySuffix = ".ghe.com"

// IsGitHubTenancyHost reports whether host names a GitHub Enterprise Cloud
// data-residency tenant repository host (single-label `<tenant>.ghe.com` on
// the default port). Service subdomains (`api.acme.ghe.com`, `raw.acme.ghe.com`)
// and bare `ghe.com` return false.
func IsGitHubTenancyHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if !strings.HasSuffix(h, gheTenancySuffix) || len(h) <= len(gheTenancySuffix) {
		return false
	}
	label := h[:len(h)-len(gheTenancySuffix)]
	return validDNSLabel(label)
}

// IsGitHubCloudHost reports whether host is served by GitHub's cloud platform:
// public github.com or a GHE.com data-residency tenant host (default port).
func IsGitHubCloudHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == publicGitHubHost || IsGitHubTenancyHost(h)
}

// validDNSLabel checks one RFC 1035 / 1123 DNS label: 1..63 ASCII
// alphanumerics or hyphens, not starting or ending with a hyphen.
func validDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

package computerroute

import "testing"

func TestKindOf(t *testing.T) {
	for endpoint, want := range map[string]Kind{
		"https://gpu.tail1234.ts.net":      KindTailnet,
		"https://100.101.102.103:7777":     KindTailnet,
		"https://[fd7a:115c:a1e0::1]:7777": KindTailnet,
		"https://192.168.1.4:7777":         KindLAN,
		"https://10.0.0.8":                 KindLAN,
		"https://172.20.1.1:443":           KindLAN,
		"https://[fe80::1]:7777":           KindLAN,
		"https://[fd00::4]:7777":           KindLAN,
		"https://127.0.0.1:7777":           KindLAN,
		"https://studio.local:7777":        KindLAN,
		"https://agents.example.com":       KindAddress,
		"https://8.8.8.8":                  KindAddress,
		"https://100.128.0.1":              KindAddress,
		"https://ts.net.example.com":       KindAddress,
		"not a url\x7f":                    KindAddress,
	} {
		if got := KindOf(endpoint); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

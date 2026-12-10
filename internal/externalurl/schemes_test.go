package externalurl

import (
	"testing"
)

func TestSchemeOpenable(t *testing.T) {
	for _, scheme := range []string{"http", "https", "mailto", "tel", "vscode", "obsidian", "slack", "ssh", "MAILTO"} {
		if !SchemeOpenable(scheme) {
			t.Errorf("SchemeOpenable(%q) = false, want true", scheme)
		}
	}
	for _, scheme := range []string{
		"", "c", "C", "file", "FILE", "javascript", "data", "ms-msdt", "JavaScript",
		"ms-appinstaller", "MS-APPINSTALLER",
		"ms-word", "ms-excel", "ms-powerpoint", "ms-visio", "ms-access",
		"ms-project", "ms-publisher", "ms-spd", "ms-infopath",
		"ms-hta", "mhtml", "ms-its", "its", "mk",
	} {
		if SchemeOpenable(scheme) {
			t.Errorf("SchemeOpenable(%q) = true, want false", scheme)
		}
	}
}

package provider

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestCanonicalHomeNeedsAnAbsoluteDirectory(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"", "relative/home"} {
		if home, err := CanonicalHome(dir); err == nil || !home.IsZero() {
			t.Errorf("CanonicalHome(%q) = %q, %v; want a refusal", dir, home.Dir(), err)
		}
	}
	dir := t.TempDir()
	home, err := CanonicalHome(dir + string(filepath.Separator))
	if err != nil || home.Dir() != filepath.Clean(dir) || home.Require() != nil {
		t.Fatalf("CanonicalHome(%q) = %q, %v", dir, home.Dir(), err)
	}
	if err := (Home{}).Require(); !errors.Is(err, ErrNoHome) {
		t.Fatalf("zero Home Require() = %v, want ErrNoHome", err)
	}
}

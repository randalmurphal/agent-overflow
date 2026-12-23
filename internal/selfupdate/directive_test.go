package selfupdate

import (
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
)

// validDigestHex is a syntactically valid 64-hex-char (32-byte) SHA-256.
const validDigestHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestInstallDirectiveValidate(t *testing.T) {
	base := InstallDirective{Filename: "agent-overflow-wsl-amd64.exe", Scope: "0123456789abcdef", SHA256: validDigestHex, Version: "0.0.11"}

	tests := []struct {
		name string
		d    InstallDirective
		ok   bool
	}{
		{"scoped release asset", base, true},
		{"uppercase hex digest", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: strings.ToUpper(validDigestHex), Version: base.Version}, true},
		{"prerelease version", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: base.SHA256, Version: "0.0.11-rc.1+build_5"}, true},

		{"empty filename", InstallDirective{Filename: "", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"windows traversal", InstallDirective{Filename: `..\evil.exe`, Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"unix traversal", InstallDirective{Filename: "../evil.exe", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"nested path", InstallDirective{Filename: "a/b.exe", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"parent dir", InstallDirective{Filename: "..", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"absolute windows path", InstallDirective{Filename: `C:\Windows\system32\cmd.exe`, Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"not an exe", InstallDirective{Filename: "agent-overflow-wsl-amd64", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"wrong extension", InstallDirective{Filename: "payload.dll", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"leading dot", InstallDirective{Filename: ".hidden.exe", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"embedded space", InstallDirective{Filename: "agent overflow.exe", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},
		{"over-length filename", InstallDirective{Filename: strings.Repeat("a", maxFilenameLen) + ".exe", Scope: base.Scope, SHA256: base.SHA256, Version: base.Version}, false},

		{"empty scope", InstallDirective{Filename: base.Filename, Scope: "", SHA256: base.SHA256, Version: base.Version}, false},
		{"scope windows traversal", InstallDirective{Filename: base.Filename, Scope: `..\evil`, SHA256: base.SHA256, Version: base.Version}, false},
		{"scope unix traversal", InstallDirective{Filename: base.Filename, Scope: "../evil", SHA256: base.SHA256, Version: base.Version}, false},
		{"scope nested path", InstallDirective{Filename: base.Filename, Scope: "a/b", SHA256: base.SHA256, Version: base.Version}, false},
		{"scope leading dot", InstallDirective{Filename: base.Filename, Scope: ".hidden", SHA256: base.SHA256, Version: base.Version}, false},
		{"scope embedded space", InstallDirective{Filename: base.Filename, Scope: "bad scope", SHA256: base.SHA256, Version: base.Version}, false},
		{"scope over-length", InstallDirective{Filename: base.Filename, Scope: strings.Repeat("a", maxFilenameLen+1), SHA256: base.SHA256, Version: base.Version}, false},

		{"empty digest", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: "", Version: base.Version}, false},
		{"short digest", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: validDigestHex[:32], Version: base.Version}, false},
		{"long digest", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: validDigestHex + "ab", Version: base.Version}, false},
		{"non-hex digest", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: strings.Repeat("z", 64), Version: base.Version}, false},

		{"empty version", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: base.SHA256, Version: ""}, false},
		{"version with separator", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: base.SHA256, Version: "0.0.11/../x"}, false},
		{"version with space", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: base.SHA256, Version: "0.0.11 beta"}, false},
		{"version with leading dot", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: base.SHA256, Version: ".0.0.11"}, false},
		{"over-length version", InstallDirective{Filename: base.Filename, Scope: base.Scope, SHA256: base.SHA256, Version: strings.Repeat("1", maxVersionLen+1)}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.d.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate(%+v) = %v, want nil", tc.d, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("Validate(%+v) = nil, want an error", tc.d)
			}
		})
	}
}

func TestInstallDirectiveDigest(t *testing.T) {
	d := InstallDirective{Filename: "agent-overflow-wsl-amd64.exe", SHA256: validDigestHex, Version: "0.0.11"}
	got, err := d.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if len(got) != 32 {
		t.Fatalf("Digest len = %d, want 32", len(got))
	}
	if hex.EncodeToString(got) != validDigestHex {
		t.Fatalf("Digest = %x, want %s", got, validDigestHex)
	}

	if _, err := (InstallDirective{SHA256: validDigestHex[:32]}).Digest(); err == nil {
		t.Fatal("Digest of a short hex string = nil error, want an error")
	}
}

func TestStagingScopeDirAndResolveStagedPath(t *testing.T) {
	a := StagingScopeDir("Ubuntu", "/home/user/.local/share/agent-overflow")
	aCase := StagingScopeDir("ubuntu", "/home/user/.local/share/agent-overflow/")
	bDistro := StagingScopeDir("Ubuntu-24.04", "/home/user/.local/share/agent-overflow")
	bData := StagingScopeDir("Ubuntu", "/home/user/.local/share/agent-overflow-dev")

	if a != aCase {
		t.Fatalf("StagingScopeDir differed on case/trailing slash: %q vs %q", a, aCase)
	}
	if a == bDistro {
		t.Fatalf("distinct distros produced same scope %q", a)
	}
	if a == bData {
		t.Fatalf("distinct markerDirs produced same scope %q", a)
	}
	if err := validateStagingScope(a); err != nil {
		t.Fatalf("StagingScopeDir(%q) failed validation: %v", a, err)
	}

	root := t.TempDir()
	scoped, err := ResolveStagedPath(root, InstallDirective{
		Filename: "agent-overflow-wsl-amd64.exe",
		Scope:    a,
		SHA256:   validDigestHex,
		Version:  "0.0.11",
	})
	if err != nil {
		t.Fatalf("ResolveStagedPath(scoped): %v", err)
	}
	if want := filepath.Join(root, StagingDirName, a, "agent-overflow-wsl-amd64.exe"); scoped != want {
		t.Fatalf("ResolveStagedPath(scoped) = %q, want %q", scoped, want)
	}

	if _, err := ResolveStagedPath(root, InstallDirective{
		Filename: "agent-overflow-wsl-amd64.exe",
		SHA256:   validDigestHex,
		Version:  "0.0.11",
	}); err == nil {
		t.Fatal("ResolveStagedPath with empty scope = nil error, want error")
	}

	if _, err := ResolveStagedPath("", InstallDirective{Filename: "agent-overflow-wsl-amd64.exe", Scope: a, SHA256: validDigestHex, Version: "0.0.11"}); err == nil {
		t.Fatal("ResolveStagedPath with empty configDir = nil error, want error")
	}
	if _, err := ResolveStagedPath(root, InstallDirective{Filename: "agent-overflow-wsl-amd64.exe", Scope: "../escape", SHA256: validDigestHex, Version: "0.0.11"}); err == nil {
		t.Fatal("ResolveStagedPath with traversal scope = nil error, want error")
	}
}

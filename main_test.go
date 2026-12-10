package main

import (
	"os"
	"testing"

	"agent-overflow/internal/bundle"
	"agent-overflow/internal/testutil/providerpath"
)

func TestMain(m *testing.M) {
	os.Exit(providerpath.Run(m))
}

// The hello frame advertises the embedded shell build, so a file the parser
// refuses would silently stop every phone from being offered its APK.
func TestAndroidShellBuildMeetsBundleFloor(t *testing.T) {
	if _, err := bundle.ParseShellBuild(shellBuildText); err != nil {
		t.Fatal(err)
	}
}

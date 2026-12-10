// Package main is the agent-overflow executable. It holds what must live in
// the root package: the embedded frontend and shell build, the values the
// build stamps with -ldflags -X main.*, and the App type Wails binds as
// main.App. internal/boot runs everything else.
package main

import (
	"embed"

	"agent-overflow/internal/boot"
)

//go:embed all:frontend/dist
var assets embed.FS

// shellBuildText is the Android versionCode released with this build. The
// hello frame advertises it so a paired phone can offer that release's APK.
//
//go:embed mobile/shell-build.txt
var shellBuildText string

// version is stamped at link time via `-ldflags="-X main.version=..."`.
// Defaults to "dev" for unstamped builds (bare `go build`, IDE runs).
// Single source of truth is build/config.yml#info.version; the
// production Taskfiles read it as {{.VERSION}} and pass it through
// ldflags.
var version = "dev"

// nativeMode is stamped to "dev" by Wails dev builds. Production defaults to
// embedded assets even if FRONTEND_DEVSERVER_URL leaks in from a dirty shell.
var nativeMode = "prod"

func main() {
	boot.Main(boot.Config{
		Assets:         assets,
		ShellBuildText: shellBuildText,
		Version:        version,
		NativeMode:     nativeMode,
		Desktop:        desktopConfig(),
	})
}

#!/usr/bin/env sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
VERSION=""
SKIP_MACOS=0
SKIP_WSL=0
ONLY_MACOS=0

usage() {
	cat <<'USAGE'
Usage: scripts/build-release.sh [--version VERSION] [--skip-macos] [--skip-wsl] [--only-macos]

Builds release artifacts from the current checkout into dist/release/VERSION.
The tree must be clean before and after the build so generated metadata cannot
silently drift.
USAGE
}

while [ "$#" -gt 0 ]; do
	case "$1" in
		--version)
			VERSION=${2:-}
			[ -n "$VERSION" ] || { echo "ERROR: --version requires a value" >&2; exit 2; }
			shift 2
			;;
		--skip-macos)
			SKIP_MACOS=1
			shift
			;;
		--skip-wsl)
			SKIP_WSL=1
			shift
			;;
		--only-macos)
			ONLY_MACOS=1
			shift
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "ERROR: unknown argument: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

if [ "$ONLY_MACOS" -eq 1 ] && [ "$SKIP_MACOS" -eq 1 ]; then
	echo "ERROR: --only-macos and --skip-macos are mutually exclusive" >&2
	exit 2
fi

# The frontend build stamps its bundle with the bare package version only
# when told it is a release; every other build is a development prerelease
# of the next patch (frontend/scripts/bundleId.ts).
export AO_RELEASE_BUILD=1

if [ -z "$VERSION" ]; then
	VERSION=$(sed -n 's/^  version: "\([^"]*\)"/\1/p' "$ROOT_DIR/build/config.yml")
fi
[ -n "$VERSION" ] || { echo "ERROR: could not read build/config.yml info.version" >&2; exit 1; }

. "$ROOT_DIR/scripts/release-common.sh"

# The headless artifact is what `agent-overflow serve` runs on a machine with
# no desktop session: `-tags nogui` links no GTK and no WebKit, so it installs
# on a server that has neither. The flag set is deliberately the SAME one
# build/windows/Taskfile.yml uses for the WSL payload — that binary is this
# binary, and two shipping artifacts built with one tag should not disagree
# about how they were built. It is built here rather than copied out of the WSL
# leg so --skip-wsl cannot silently drop it from a release.
#
# Depends on frontend/dist being fresh, so it must run after `make build`.
build_headless_linux() {
	out=$1
	GOOS=linux GOARCH=amd64 CGO_ENABLED=1 go build \
		-tags production,nogui \
		-trimpath \
		-buildvcs=false \
		-ldflags="-w -s -X main.version=$VERSION" \
		-o "$out" \
		"$ROOT_DIR"
}

# The Darwin zip is arch-labeled and the in-app updater matches assets by that
# label, so a mislabeled slice would ship an unrunnable build to updaters.
validate_arm64_macho() {
	path=$1
	[ -f "$path" ] || { echo "ERROR: missing macOS binary: $path" >&2; exit 1; }
	if command -v lipo >/dev/null 2>&1; then
		archs=$(lipo -archs "$path" 2>/dev/null || true)
		case "$archs" in
			*arm64*) ;;
			*)
				echo "ERROR: macOS binary has no arm64 slice (archs: ${archs:-unreadable}): $path" >&2
				exit 1
				;;
		esac
	else
		desc=$(file -b "$path" 2>/dev/null || true)
		case "$desc" in
			*arm64*) ;;
			*)
				echo "ERROR: macOS binary is not arm64 (file: ${desc:-unreadable}): $path" >&2
				exit 1
				;;
		esac
	fi
}

package_darwin_zips() {
	app="$ROOT_DIR/bin/agent-overflow.app"
	validate_arm64_macho "$app/Contents/MacOS/agent-overflow"
	"$ROOT_DIR/scripts/verify-macos-app.sh" "$app"
	( cd "$ROOT_DIR/bin" && zip -qry "$OUT_DIR/agent-overflow-darwin-arm64.zip" "agent-overflow.app" )
}

validate_version
require_clean_tree
sync_version

OUT_DIR="$ROOT_DIR/dist/release/$VERSION"
release_root="$ROOT_DIR/dist/release"
mkdir -p "$release_root"
case "$(cd "$release_root" && pwd)/$VERSION" in
	"$(cd "$release_root" && pwd)"/*) ;;
	*) echo "ERROR: refusing to write outside dist/release: $OUT_DIR" >&2; exit 1 ;;
esac
rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR"

if [ "$ONLY_MACOS" -eq 0 ]; then
	echo "==> Building Linux artifact"
	case "$(uname -s):$(uname -m)" in
	Linux:x86_64|Linux:amd64)
			make -C "$ROOT_DIR" build VERSION="$VERSION"
			validate_elf "$ROOT_DIR/bin/agent-overflow"
			copy_file "$ROOT_DIR/bin/agent-overflow" "$OUT_DIR/agent-overflow-linux-amd64"

			echo "==> Building headless Linux artifact"
			build_headless_linux "$ROOT_DIR/bin/agent-overflow-headless"
			validate_elf "$ROOT_DIR/bin/agent-overflow-headless"
			copy_file "$ROOT_DIR/bin/agent-overflow-headless" "$OUT_DIR/agent-overflow-headless-linux-amd64"
			;;
	*)
			echo "ERROR: Linux amd64 release artifacts must be built on Linux amd64/WSL." >&2
			echo "       Rerun there, or use --only-macos for the Mac artifact." >&2
			exit 1
			;;
	esac

	if [ "$SKIP_WSL" -eq 0 ]; then
		case "$(uname -s)" in
			Linux)
				echo "==> Building Windows WSL launcher"
				make -C "$ROOT_DIR" build-wsl WSL_VERSION="$VERSION" WSL_FORCE_RELINK=1
				validate_elf "$ROOT_DIR/bin/agent-overflow-linux"
				validate_launcher "$ROOT_DIR/bin/agent-overflow.exe"
				copy_file "$ROOT_DIR/bin/agent-overflow.exe" "$OUT_DIR/agent-overflow-wsl-amd64.exe"
				;;
			*)
				echo "==> Skipping WSL launcher build on $(uname -s); rerun on Linux/WSL for Windows artifacts."
				;;
		esac
	fi
fi

if [ "$SKIP_MACOS" -eq 0 ]; then
	case "$(uname -s)" in
		Darwin)
			echo "==> Building macOS app bundle (arm64)"
			( cd "$ROOT_DIR" && VERSION="$VERSION" GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)" go tool wails3 task darwin:package )
			package_darwin_zips
			;;
		*)
			echo "ERROR: macOS release artifacts must be built on macOS." >&2
			exit 1
			;;
	esac
fi

"$ROOT_DIR/scripts/package-release-assets.sh" "$OUT_DIR"

require_clean_tree
echo "Release artifacts written to $OUT_DIR"

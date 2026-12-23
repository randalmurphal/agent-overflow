#!/usr/bin/env sh
# Checks scripts/release-service-smoke.sh against a stand-in gh and make:
# happy path downloads, SHA-256-verifies, and invokes make service-artifact-smoke;
# matching versions, no-release repos, and missing assets skip cleanly; GitHub
# API errors and checksum mismatches fail before invoking make.
# shellcheck disable=SC2006 # backquotes after the handlers: internal/repotest/shell_signals_unix_test.go
set -eu

ROOT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
TMP_PREFIX=${TMPDIR:-/tmp}/ao-test-release-service-smoke.$$.
trap 'rm -rf "$TMP_PREFIX"*' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
TMP_DIR=`mktemp -d "${TMP_PREFIX}XXXXXX"`

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{ print $1 }'
	else
		shasum -a 256 "$1" | awk '{ print $1 }'
	fi
}

BIN_DIR="$TMP_DIR/bin"
FIX_DIR="$TMP_DIR/fixtures"
mkdir -p "$BIN_DIR" "$FIX_DIR"

printf 'candidate-bytes\n' > "$TMP_DIR/candidate.zip"
printf 'baseline-zip-bytes\n' > "$FIX_DIR/agent-overflow-darwin-arm64.zip"
printf 'baseline-elf-bytes\n' > "$FIX_DIR/agent-overflow-headless-linux-amd64"
ZIP_SUM=`sha256_of "$FIX_DIR/agent-overflow-darwin-arm64.zip"`
ELF_SUM=`sha256_of "$FIX_DIR/agent-overflow-headless-linux-amd64"`

cat > "$BIN_DIR/gh" <<'GH'
#!/bin/sh
set -eu
case "$1 $2" in
	"repo view")
		echo "example/agent-overflow"
		;;
	"release view")
		if [ -n "${FAKE_GH_ERROR:-}" ]; then
			echo "$FAKE_GH_ERROR" >&2
			exit 1
		fi
		if [ -n "${FAKE_PREVIOUS:-}" ]; then
			echo "$FAKE_PREVIOUS"
		else
			echo "release not found" >&2
			exit 1
		fi
		;;
	"release download")
		dir=""
		pattern=""
		shift 3
		while [ $# -gt 0 ]; do
			case "$1" in
				-R) shift 2 ;;
				-D) dir=$2; shift 2 ;;
				-p) pattern=$2; shift 2 ;;
				*) shift ;;
			esac
		done
		cp "$FIX_DIR/$pattern" "$dir/$pattern"
		;;
	*)
		echo "unexpected gh invocation: $*" >&2
		exit 1
		;;
esac
GH
chmod +x "$BIN_DIR/gh"

MAKE_LOG="$TMP_DIR/make.log"
cat > "$BIN_DIR/fake-make" <<'MK'
#!/bin/sh
printf '%s|%s|%s\n' "$*" "${AO_SERVICE_SMOKE_BASELINE:-}" "${AO_SERVICE_SMOKE_CANDIDATE:-}" >> "$MAKE_LOG"
MK
chmod +x "$BIN_DIR/fake-make"

export PATH="$BIN_DIR:$PATH"
export FIX_DIR MAKE_LOG
export MAKE="$BIN_DIR/fake-make"

# 1. Happy path for macOS ZIP asset (with ./ prefix as SHASUMS256 uses).
printf '%s  ./agent-overflow-darwin-arm64.zip\n%s  ./agent-overflow-headless-linux-amd64\n' "$ZIP_SUM" "$ELF_SUM" > "$FIX_DIR/SHASUMS256"
: > "$MAKE_LOG"
FAKE_PREVIOUS=v0.0.22 "$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-darwin-arm64.zip \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-1" > /dev/null
want="service-artifact-smoke|$TMP_DIR/cache-1/v0.0.22/agent-overflow-darwin-arm64.zip|$TMP_DIR/candidate.zip"
got=`cat "$MAKE_LOG"`
[ "$got" = "$want" ] || fail "happy path zip: got $got, want $want"

# 2. Happy path for Linux binary sets executable bit.
: > "$MAKE_LOG"
FAKE_PREVIOUS=v0.0.22 "$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-headless-linux-amd64 \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-2" > /dev/null
[ -x "$TMP_DIR/cache-2/v0.0.22/agent-overflow-headless-linux-amd64" ] || fail "linux baseline was not marked executable"
got=`cat "$MAKE_LOG"`
want="service-artifact-smoke|$TMP_DIR/cache-2/v0.0.22/agent-overflow-headless-linux-amd64|$TMP_DIR/candidate.zip"
[ "$got" = "$want" ] || fail "happy path linux: got $got, want $want"

# 3. Matching version skips cleanly without calling make.
: > "$MAKE_LOG"
FAKE_PREVIOUS=v0.1.0 "$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-darwin-arm64.zip \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-3" > /dev/null
got=`cat "$MAKE_LOG"`
[ -z "$got" ] || fail "same-version skip invoked make: $got"

# 4. Positive "release not found" skips cleanly without calling make.
: > "$MAKE_LOG"
out=`"$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-darwin-arm64.zip \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-4"`
got=`cat "$MAKE_LOG"`
[ -z "$got" ] || fail "no-release skip invoked make: $got"
case "$out" in
	*"has no previous release"*) ;;
	*) fail "no-release skip did not log notice: $out" ;;
esac

# 5. GitHub API / auth failure fails non-zero rather than skipping green.
: > "$MAKE_LOG"
if FAKE_GH_ERROR="HTTP 502: Bad Gateway" "$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-darwin-arm64.zip \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-5" > /dev/null 2>&1; then
	fail "gh API failure was silently skipped"
fi
got=`cat "$MAKE_LOG"`
[ -z "$got" ] || fail "gh API failure invoked make: $got"

# 6. Missing asset in SHASUMS256 skips cleanly and emits a warning in CI.
printf '%s  ./agent-overflow-headless-linux-amd64\n' "$ELF_SUM" > "$FIX_DIR/SHASUMS256"
: > "$MAKE_LOG"
out=`GITHUB_ACTIONS=true FAKE_PREVIOUS=v0.0.22 "$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-darwin-arm64.zip \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-6"`
got=`cat "$MAKE_LOG"`
[ -z "$got" ] || fail "missing-asset skip invoked make: $got"
case "$out" in
	*"::warning::service-artifact-smoke skipped: v0.0.22 does not publish agent-overflow-darwin-arm64.zip"*) ;;
	*) fail "missing-asset skip did not emit CI warning: $out" ;;
esac

# 7. Checksum mismatch fails non-zero and does not invoke make.
printf '0000000000000000000000000000000000000000000000000000000000000000  ./agent-overflow-darwin-arm64.zip\n' > "$FIX_DIR/SHASUMS256"
: > "$MAKE_LOG"
if FAKE_PREVIOUS=v0.0.22 "$ROOT_DIR/scripts/release-service-smoke.sh" \
	--version 0.1.0 \
	--asset agent-overflow-darwin-arm64.zip \
	--candidate "$TMP_DIR/candidate.zip" \
	--cache-dir "$TMP_DIR/cache-7" > /dev/null 2>&1; then
	fail "checksum mismatch was accepted"
fi
got=`cat "$MAKE_LOG"`
[ -z "$got" ] || fail "checksum mismatch invoked make: $got"
[ ! -e "$TMP_DIR/cache-7/v0.0.22/agent-overflow-darwin-arm64.zip" ] || fail "checksum mismatch left corrupt baseline cached"

echo "release-service-smoke.sh tests passed"

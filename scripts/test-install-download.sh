#!/usr/bin/env sh
# shellcheck disable=SC2006 # backquotes after the handlers: internal/repotest/shell_signals_unix_test.go
set -eu

ROOT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
TMP_PREFIX=${TMPDIR:-/tmp}/ao-test-install-download.$$.
trap 'rm -rf "$TMP_PREFIX"*' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
TMP_DIR=`mktemp -d "${TMP_PREFIX}XXXXXX"`

make_fake_release() {
	dir=$1
	mkdir -p "$dir"
	printf '#!/usr/bin/env sh\nexit 0\n' > "$dir/agent-overflow-linux-amd64"
	chmod +x "$dir/agent-overflow-linux-amd64"
	printf '#!/usr/bin/env sh\n# headless\nexit 0\n' > "$dir/agent-overflow-headless-linux-amd64"
	chmod +x "$dir/agent-overflow-headless-linux-amd64"
	printf 'fake windows launcher\n' > "$dir/agent-overflow-wsl-amd64.exe"
	macos_stage=$TMP_DIR/macos-stage
	mkdir -p "$macos_stage/Agent Overflow.app/Contents/MacOS"
	printf '#!/usr/bin/env sh\nexit 0\n' > "$macos_stage/Agent Overflow.app/Contents/MacOS/agent-overflow"
	chmod +x "$macos_stage/Agent Overflow.app/Contents/MacOS/agent-overflow"
	( cd "$macos_stage" && zip -qry "$dir/agent-overflow-darwin-arm64.zip" "Agent Overflow.app" )
	"$ROOT_DIR/scripts/package-release-assets.sh" "$dir"
	[ ! -e "$dir/agent-overflow.desktop" ] || {
		echo "ERROR: release packaging emitted the redundant Linux desktop entry" >&2
		exit 1
	}
}

make_fake_noremote_release() {
	dir=$1
	mkdir -p "$dir"
	printf 'fake windows launcher without remote access\n' > "$dir/agent-overflow-wsl-noremote-amd64.exe"
	"$ROOT_DIR/scripts/package-release-assets.sh" "$dir" --wsl-only
}

make_fake_wsl_tools() {
	bin_dir=$1
	mkdir -p "$bin_dir"
	cat > "$bin_dir/cmd.exe" <<'EOF'
#!/usr/bin/env sh
printf 'C:\\Users\\Test\\AppData\\Local\r\n'
EOF
	chmod +x "$bin_dir/cmd.exe"
	cat > "$bin_dir/wslpath" <<EOF
#!/usr/bin/env sh
printf '%s\n' '$TMP_DIR/windows-localappdata'
EOF
	chmod +x "$bin_dir/wslpath"
}

assert_fails() {
	if "$@"; then
		echo "ERROR: expected command to fail: $*" >&2
		exit 1
	fi
}

# These are synthetic amd64 Linux/WSL artifacts. Simulate their target
# architecture so the packaging test runs on an Apple Silicon build host too;
# the installer's real architecture check must remain enabled in production.
real_uname=`command -v uname`
mkdir -p "$TMP_DIR/tools"
cat > "$TMP_DIR/tools/uname" <<'EOF'
#!/usr/bin/env sh
if [ "${1:-}" = -m ]; then
  echo x86_64
elif [ "${1:-}" = -s ] && [ -n "${AO_TEST_UNAME_S:-}" ]; then
  echo "$AO_TEST_UNAME_S"
else
  exec "$AO_TEST_REAL_UNAME" "$@"
fi
EOF
chmod +x "$TMP_DIR/tools/uname"
export AO_TEST_REAL_UNAME="$real_uname"
# Every source below is a local directory or a refused URL, so nothing may
# reach the network. These stand-ins record any download attempt.
network_marker=$TMP_DIR/network-attempted
for tool in curl wget; do
	printf '#!/usr/bin/env sh\necho "$0 $*" >> "%s"\nexit 1\n' "$network_marker" > "$TMP_DIR/tools/$tool"
	chmod +x "$TMP_DIR/tools/$tool"
done
# Desktop cache refreshes only record that they ran.
cache_log=$TMP_DIR/desktop-cache.log
for tool in update-desktop-database gtk-update-icon-cache; do
	printf '#!/usr/bin/env sh\necho "$0 $*" >> "%s"\n' "$cache_log" > "$TMP_DIR/tools/$tool"
	chmod +x "$TMP_DIR/tools/$tool"
done
export PATH="$TMP_DIR/tools:$PATH"

release_dir=$TMP_DIR/release
make_fake_release "$release_dir"

echo "==> Linux download dry-run"
"$ROOT_DIR/scripts/install.sh" --linux --download --source "$release_dir" --prefix "$TMP_DIR/linux-prefix" --dry-run >/dev/null

echo "==> macOS download dry-run"
"$ROOT_DIR/scripts/install.sh" --macos --download --source "$release_dir" --dry-run >/dev/null

echo "==> macOS download install"
HOME="$TMP_DIR/macos-home" "$ROOT_DIR/scripts/install.sh" --macos --download --source "$release_dir" >/dev/null
[ -d "$TMP_DIR/macos-home/Applications/Agent Overflow.app" ] || {
	echo "ERROR: macOS install did not copy app bundle" >&2
	exit 1
}

echo "==> WSL download dry-run"
fake_bin=$TMP_DIR/fake-wsl-bin
make_fake_wsl_tools "$fake_bin"
WSL_DISTRO_NAME=TestDistro \
	AO_INSTALL_CMD_EXE="$fake_bin/cmd.exe" \
	AO_INSTALL_APPDATA="C:\\Users\\Test\\AppData\\Roaming" \
	AO_INSTALL_WSLPATH="$fake_bin/wslpath" \
	"$ROOT_DIR/scripts/install.sh" --wsl --download --source "$release_dir" --dry-run >/dev/null

run_wsl_install() {
	WSL_DISTRO_NAME=TestDistro \
		AO_INSTALL_CMD_EXE="$fake_bin/cmd.exe" \
		AO_INSTALL_APPDATA="C:\\Users\\Test\\AppData\\Roaming" \
		AO_INSTALL_WSLPATH="$fake_bin/wslpath" \
		"$ROOT_DIR/scripts/install.sh" "$@"
}

noremote_dir=$TMP_DIR/release-noremote
make_fake_noremote_release "$noremote_dir"

echo "==> WSL noremote download dry-run"
noremote_out=`run_wsl_install --wsl --noremote --download --source "$noremote_dir" --dry-run`
printf '%s\n' "$noremote_out" | grep -q 'agent-overflow-wsl-noremote-amd64.exe' || {
	echo "ERROR: --noremote did not install the noremote launcher" >&2
	printf '%s\n' "$noremote_out" >&2
	exit 1
}
if printf '%s\n' "$noremote_out" | grep -q 'agent-overflow-wsl-amd64.exe'; then
	echo "ERROR: --noremote installed the standard launcher" >&2
	exit 1
fi

echo "==> WSL standard download does not take the noremote or headless binary"
standard_out=`run_wsl_install --wsl --download --source "$release_dir" --dry-run`
if printf '%s\n' "$standard_out" | grep -q 'noremote\|headless'; then
	echo "ERROR: the standard install named the noremote launcher" >&2
	exit 1
fi

echo "==> WSL noremote from a standard release fails"
assert_fails run_wsl_install --wsl --noremote --download --source "$release_dir" --dry-run >/dev/null 2>&1

echo "==> WSL noremote checksum mismatch fails"
bad_noremote=$TMP_DIR/bad-release-noremote
mkdir -p "$bad_noremote"
cp "$noremote_dir"/* "$bad_noremote"/
printf '0000000000000000000000000000000000000000000000000000000000000000  ./agent-overflow-wsl-noremote-amd64.exe\n' > "$bad_noremote/SHASUMS256"
assert_fails run_wsl_install --wsl --noremote --download --source "$bad_noremote" --dry-run >/dev/null 2>&1

echo "==> WSL noremote download without a source fails"
assert_fails run_wsl_install --wsl --noremote --download --dry-run >/dev/null 2>&1

echo "==> noremote outside WSL fails"
assert_fails "$ROOT_DIR/scripts/install.sh" --linux --noremote --download --source "$release_dir" --prefix "$TMP_DIR/linux-prefix" --dry-run >/dev/null 2>&1

echo "==> Checksum mismatch fails"
bad_dir=$TMP_DIR/bad-release
mkdir -p "$bad_dir"
cp "$release_dir"/* "$bad_dir"/
printf '0000000000000000000000000000000000000000000000000000000000000000  agent-overflow-linux-amd64\n' > "$bad_dir/SHASUMS256"
assert_fails "$ROOT_DIR/scripts/install.sh" --linux --download --source "$bad_dir" --dry-run >/dev/null 2>&1

# assert_usage_error MESSAGE ARGS... runs an install that must exit 2
# with MESSAGE on stderr.
assert_usage_error() {
	message=$1
	shift
	usage_err=$TMP_DIR/usage.err
	status=0
	"$ROOT_DIR/scripts/install.sh" "$@" >/dev/null 2>"$usage_err" || status=$?
	[ "$status" -eq 2 ] || { echo "ERROR: expected exit 2, got $status: $*" >&2; cat "$usage_err" >&2; exit 1; }
	grep -q -- "$message" "$usage_err" || { echo "ERROR: expected \"$message\" from: $*" >&2; cat "$usage_err" >&2; exit 1; }
}

# assert_install_fails MESSAGE ARGS... runs an install that must fail with
# MESSAGE on stderr.
assert_install_fails() {
	message=$1
	shift
	install_err=$TMP_DIR/install.err
	if "$ROOT_DIR/scripts/install.sh" "$@" >/dev/null 2>"$install_err"; then
		echo "ERROR: expected the install to fail: $*" >&2
		exit 1
	fi
	grep -q -- "$message" "$install_err" || { echo "ERROR: expected \"$message\" from: $*" >&2; cat "$install_err" >&2; exit 1; }
}

# assert_same FILE WANT names an installed file whose bytes must be WANT's.
assert_same() {
	cmp -s "$1" "$2" || { echo "ERROR: $1 is not $2" >&2; exit 1; }
}

echo "==> Linux desktop download install is unchanged"
desktop_prefix=$TMP_DIR/desktop-prefix
desktop_out=`"$ROOT_DIR/scripts/install.sh" --linux --download --source "$release_dir" --prefix "$desktop_prefix"`
assert_same "$desktop_prefix/bin/agent-overflow" "$release_dir/agent-overflow-linux-amd64"
[ -f "$desktop_prefix/share/applications/agent-overflow.desktop" ] || { echo "ERROR: the desktop install wrote no desktop entry" >&2; exit 1; }
assert_same "$desktop_prefix/share/icons/hicolor/128x128/apps/agent-overflow.png" "$release_dir/appicon.png"
if printf '%s\n' "$desktop_out" | grep -q headless; then
	echo "ERROR: the desktop install named the headless binary" >&2
	exit 1
fi
grep -q 'update-desktop-database' "$cache_log" && grep -q 'gtk-update-icon-cache' "$cache_log" || { echo "ERROR: the desktop install refreshed no caches" >&2; exit 1; }
rm -f "$cache_log"

echo "==> Linux headless download install"
headless_prefix=$TMP_DIR/headless-prefix
headless_out=`"$ROOT_DIR/scripts/install.sh" --linux --headless --download --source "$release_dir" --prefix "$headless_prefix"`
assert_same "$headless_prefix/bin/agent-overflow" "$release_dir/agent-overflow-headless-linux-amd64"
[ -x "$headless_prefix/bin/agent-overflow" ] || { echo "ERROR: the headless binary is not executable" >&2; exit 1; }
[ ! -e "$headless_prefix/share" ] || { echo "ERROR: the headless install wrote desktop files:" >&2; find "$headless_prefix/share" >&2; exit 1; }
if printf '%s\n' "$headless_out" | grep -q 'appicon\|desktop entry\|update-desktop-database\|gtk-update-icon-cache'; then
	echo "ERROR: the headless install touched desktop integration:" >&2
	printf '%s\n' "$headless_out" >&2
	exit 1
fi

echo "==> Linux headless install auto-detects Linux"
auto_prefix=$TMP_DIR/headless-auto-prefix
AO_TEST_UNAME_S=Linux "$ROOT_DIR/scripts/install.sh" --headless --source "$release_dir" --prefix "$auto_prefix" >/dev/null
assert_same "$auto_prefix/bin/agent-overflow" "$release_dir/agent-overflow-headless-linux-amd64"
( AO_TEST_UNAME_S=Darwin assert_usage_error '--headless applies only to Linux' --headless --source "$release_dir" --prefix "$auto_prefix" --dry-run )

echo "==> Linux headless over a desktop install removes its desktop entry"
replaced_out=`"$ROOT_DIR/scripts/install.sh" --linux --headless --download --source "$release_dir" --prefix "$desktop_prefix"`
printf '%s\n' "$replaced_out" | grep -q "Replaced desktop install at $desktop_prefix/bin/agent-overflow" || {
	echo "ERROR: replacing a desktop install did not say so" >&2
	printf '%s\n' "$replaced_out" >&2
	exit 1
}
if printf '%s\n' "$headless_out" | grep -q 'Replaced desktop install'; then
	echo "ERROR: a fresh headless install claimed to replace a desktop install" >&2
	exit 1
fi
assert_same "$desktop_prefix/bin/agent-overflow" "$release_dir/agent-overflow-headless-linux-amd64"
[ ! -e "$desktop_prefix/share/applications/agent-overflow.desktop" ] || { echo "ERROR: a desktop entry for the headless binary remains" >&2; exit 1; }
[ ! -e "$desktop_prefix/share/icons/hicolor/128x128/apps/agent-overflow.png" ] || { echo "ERROR: the desktop icon remains" >&2; exit 1; }

echo "==> Linux headless from a release directory without desktop assets"
headless_only=$TMP_DIR/headless-only-release
mkdir -p "$headless_only"
cp "$release_dir/agent-overflow-headless-linux-amd64" "$headless_only"/
( cd "$headless_only" && sha256sum ./agent-overflow-headless-linux-amd64 > SHASUMS256 2>/dev/null || shasum -a 256 ./agent-overflow-headless-linux-amd64 > SHASUMS256 )
headless_only_prefix=$TMP_DIR/headless-only-prefix
"$ROOT_DIR/scripts/install.sh" --linux --headless --source "$headless_only" --prefix "$headless_only_prefix" >/dev/null
assert_same "$headless_only_prefix/bin/agent-overflow" "$release_dir/agent-overflow-headless-linux-amd64"
assert_install_fails 'is missing agent-overflow-linux-amd64' --linux --source "$headless_only" --prefix "$TMP_DIR/desktop-from-headless-only" --dry-run

echo "==> Linux headless checksum mismatch and missing digest fail"
bad_headless=$TMP_DIR/bad-headless-release
mkdir -p "$bad_headless"
cp "$headless_only"/* "$bad_headless"/
printf '0000000000000000000000000000000000000000000000000000000000000000  ./agent-overflow-headless-linux-amd64\n' > "$bad_headless/SHASUMS256"
assert_install_fails 'checksum mismatch for agent-overflow-headless-linux-amd64' --linux --headless --source "$bad_headless" --prefix "$TMP_DIR/bad-headless-prefix"
grep -v headless "$release_dir/SHASUMS256" > "$bad_headless/SHASUMS256"
assert_install_fails 'SHASUMS256 has no entry for agent-overflow-headless-linux-amd64' --linux --headless --source "$bad_headless" --prefix "$TMP_DIR/bad-headless-prefix"
rm "$bad_headless/SHASUMS256"
assert_install_fails 'is missing SHASUMS256' --linux --headless --source "$bad_headless" --prefix "$TMP_DIR/bad-headless-prefix"
[ ! -e "$TMP_DIR/bad-headless-prefix" ] || { echo "ERROR: an unverified headless binary was installed" >&2; exit 1; }

echo "==> Linux headless from a supplied binary"
for order in path-first flag-first; do
	positional_prefix=$TMP_DIR/headless-positional-$order
	if [ "$order" = path-first ]; then
		"$ROOT_DIR/scripts/install.sh" --linux "$release_dir/agent-overflow-headless-linux-amd64" --headless --prefix "$positional_prefix" >/dev/null
	else
		"$ROOT_DIR/scripts/install.sh" --headless --linux "$release_dir/agent-overflow-headless-linux-amd64" --prefix "$positional_prefix" >/dev/null
	fi
	assert_same "$positional_prefix/bin/agent-overflow" "$release_dir/agent-overflow-headless-linux-amd64"
	[ ! -e "$positional_prefix/share" ] || { echo "ERROR: the supplied headless install wrote desktop files" >&2; exit 1; }
done

echo "==> Linux headless dry-run writes nothing"
dry_prefix=$TMP_DIR/headless-dry-prefix
dry_out=`"$ROOT_DIR/scripts/install.sh" --linux --headless --source "$release_dir" --prefix "$dry_prefix" --dry-run`
dry_staged="$dry_prefix/bin/.agent-overflow.tmp.XXXXXX"
for step in "cp .*/agent-overflow-headless-linux-amd64 $dry_staged" "chmod 0755 $dry_staged" "mv -f $dry_staged $dry_prefix/bin/agent-overflow"; do
	printf '%s\n' "$dry_out" | grep -q -- "$step" || {
		echo "ERROR: the headless dry-run did not plan \"$step\"" >&2
		printf '%s\n' "$dry_out" >&2
		exit 1
	}
done
if printf '%s\n' "$dry_out" | grep -q 'desktop entry\|appicon'; then
	echo "ERROR: the headless dry-run planned desktop integration" >&2
	exit 1
fi
[ ! -e "$dry_prefix" ] || { echo "ERROR: the headless dry-run wrote files" >&2; exit 1; }

# no_staged_files DIR fails when an install left a temp file in DIR.
no_staged_files() {
	leftover=`find "$1" -name '.agent-overflow.tmp.*' 2>/dev/null`
	[ -z "$leftover" ] || { echo "ERROR: the install left temp files: $leftover" >&2; exit 1; }
}

echo "==> Linux headless replaces a symlink, not its target"
link_prefix=$TMP_DIR/headless-link-prefix
mkdir -p "$link_prefix/bin"
printf 'kept bytes\n' > "$TMP_DIR/link-target"
cp "$TMP_DIR/link-target" "$TMP_DIR/link-target.orig"
ln -s "$TMP_DIR/link-target" "$link_prefix/bin/agent-overflow"
"$ROOT_DIR/scripts/install.sh" --linux --headless --source "$release_dir" --prefix "$link_prefix" >/dev/null
[ ! -L "$link_prefix/bin/agent-overflow" ] || { echo "ERROR: the symlink was written through instead of replaced" >&2; exit 1; }
assert_same "$link_prefix/bin/agent-overflow" "$release_dir/agent-overflow-headless-linux-amd64"
assert_same "$TMP_DIR/link-target" "$TMP_DIR/link-target.orig"
[ -x "$link_prefix/bin/agent-overflow" ] || { echo "ERROR: the replacement is not executable" >&2; exit 1; }
no_staged_files "$link_prefix/bin"
no_staged_files "$headless_prefix/bin"

echo "==> Linux headless refuses a directory at the binary path"
dir_prefix=$TMP_DIR/headless-dir-prefix
mkdir -p "$dir_prefix/bin/agent-overflow"
touch "$dir_prefix/bin/agent-overflow/marker"
assert_install_fails "$dir_prefix/bin/agent-overflow is a directory" --linux --headless --source "$release_dir" --prefix "$dir_prefix"
[ -f "$dir_prefix/bin/agent-overflow/marker" ] || { echo "ERROR: the refused install changed the directory" >&2; exit 1; }
[ "`ls -A "$dir_prefix/bin/agent-overflow"`" = marker ] || { echo "ERROR: the refused install wrote into the directory" >&2; ls -A "$dir_prefix/bin/agent-overflow" >&2; exit 1; }
no_staged_files "$dir_prefix/bin"

echo "==> Linux headless failed rename leaves no temp file and the old binary"
mv_fail_bin=$TMP_DIR/mv-fail-bin
mkdir -p "$mv_fail_bin"
printf '#!/usr/bin/env sh\necho "mv: refused by test" >&2\nexit 1\n' > "$mv_fail_bin/mv"
chmod +x "$mv_fail_bin/mv"
mv_prefix=$TMP_DIR/headless-mv-prefix
mkdir -p "$mv_prefix/bin"
printf 'old binary\n' > "$mv_prefix/bin/agent-overflow"
( PATH="$mv_fail_bin:$PATH" assert_install_fails "could not install $mv_prefix/bin/agent-overflow" --linux --headless --source "$release_dir" --prefix "$mv_prefix" )
[ "`cat "$mv_prefix/bin/agent-overflow"`" = "old binary" ] || { echo "ERROR: a failed install changed the old binary" >&2; exit 1; }
no_staged_files "$mv_prefix/bin"

echo "==> Linux headless interrupted mid-copy leaves no temp file and the old binary"
signal_bin=$TMP_DIR/signal-bin
mkdir -p "$signal_bin"
# A cp that is the staging copy signals the installer, as a person's Ctrl-C
# would; every other cp is the real one.
printf '#!/usr/bin/env sh
case "$2" in *.agent-overflow.tmp.*) kill -TERM "$PPID"; exit 0;; esac
exec /bin/cp "$@"
' > "$signal_bin/cp"
chmod +x "$signal_bin/cp"
signal_prefix=$TMP_DIR/headless-signal-prefix
mkdir -p "$signal_prefix/bin"
printf 'old binary\n' > "$signal_prefix/bin/agent-overflow"
signal_status=0
PATH="$signal_bin:$PATH" "$ROOT_DIR/scripts/install.sh" --linux --headless --source "$release_dir" --prefix "$signal_prefix" >/dev/null 2>&1 || signal_status=$?
[ "$signal_status" -eq 143 ] || { echo "ERROR: the interrupted install exited $signal_status, want 143" >&2; exit 1; }
[ "`cat "$signal_prefix/bin/agent-overflow"`" = "old binary" ] || { echo "ERROR: an interrupted install changed the old binary" >&2; exit 1; }
no_staged_files "$signal_prefix/bin"

echo "==> Linux headless into an unwritable directory leaves no temp file"
ro_prefix=$TMP_DIR/headless-ro-prefix
mkdir -p "$ro_prefix/bin"
chmod 0555 "$ro_prefix/bin"
if [ -w "$ro_prefix/bin" ]; then
	echo "    skipped: this user can write a read-only directory"
else
	assert_install_fails "could not" --linux --headless --source "$release_dir" --prefix "$ro_prefix"
	no_staged_files "$ro_prefix/bin"
	[ ! -e "$ro_prefix/bin/agent-overflow" ] || { echo "ERROR: a failed install left a binary" >&2; exit 1; }
fi
chmod 0755 "$ro_prefix/bin"

echo "==> Linux headless uninstall"
uninstall_out=`AO_TEST_UNAME_S=Linux "$ROOT_DIR/scripts/install.sh" --uninstall --headless --prefix "$headless_prefix" --dry-run`
[ -f "$headless_prefix/bin/agent-overflow" ] || { echo "ERROR: the uninstall dry-run removed the binary" >&2; exit 1; }
printf '%s\n' "$uninstall_out" | grep -q "rm -f $headless_prefix/bin/agent-overflow" || { echo "ERROR: the uninstall dry-run named no binary" >&2; exit 1; }
AO_TEST_UNAME_S=Linux "$ROOT_DIR/scripts/install.sh" --uninstall --headless --prefix "$headless_prefix" >/dev/null
[ ! -e "$headless_prefix/bin/agent-overflow" ] || { echo "ERROR: the headless uninstall left the binary" >&2; exit 1; }
AO_TEST_UNAME_S=Linux "$ROOT_DIR/scripts/install.sh" --uninstall --headless --prefix "$headless_prefix" >/dev/null
( AO_TEST_UNAME_S=Darwin assert_usage_error '--headless applies only to Linux' --uninstall --headless --prefix "$headless_prefix" --dry-run )

[ ! -e "$cache_log" ] || { echo "ERROR: a headless install refreshed desktop caches:" >&2; cat "$cache_log" >&2; exit 1; }

echo "==> Linux headless refuses other modes"
assert_usage_error '--headless applies only to Linux; it cannot be combined with --wsl' --headless --wsl --source "$release_dir" --dry-run
assert_usage_error '--headless applies only to Linux; it cannot be combined with --wsl' --wsl --headless --source "$release_dir" --dry-run
assert_usage_error '--headless applies only to Linux; it cannot be combined with --macos' --headless --macos --source "$release_dir" --dry-run
assert_usage_error '--headless cannot be combined with --noremote' --headless --noremote --source "$release_dir" --dry-run
assert_usage_error '--headless cannot be combined with --noremote' --linux --headless --noremote --source "$release_dir" --dry-run
assert_usage_error '--headless applies only to Linux; it cannot be combined with --wsl' --uninstall --headless --wsl --dry-run

echo "==> Insecure URL source fails"
assert_fails "$ROOT_DIR/scripts/install.sh" --linux --download --source "http://127.0.0.1/release" --dry-run >/dev/null 2>&1

# gitlab: sources read releases through glab. This stand-in serves releases
# from $glab_releases/TAG/ and behaves like the real CLI where the installer
# depends on it: `release download` needs an existing -D directory and exits 0
# without writing anything when no asset has the name.
glab_bin=$TMP_DIR/fake-glab-bin
glab_releases=$TMP_DIR/glab-releases
glab_log=$TMP_DIR/glab.log
mkdir -p "$glab_bin"
cat > "$glab_bin/glab" <<'EOF'
#!/usr/bin/env sh
printf '%s\n' "$*" >> "$AO_TEST_GLAB_LOG"
case "${1:-} ${2:-}" in
	"api --hostname")
		[ "$3" = example.test ] || { echo "fake glab: unexpected host $3" >&2; exit 1; }
		[ "$4" = "projects/group%2Fsub%2Fagent-overflow/releases/permalink/latest" ] || { echo "fake glab: unexpected path $4" >&2; exit 1; }
		printf '{"name":"Agent Overflow","tag_name":"%s","description":"notes, \\"tag_name\\":\\"v9.9.9\\""}\n' "$AO_TEST_GLAB_LATEST"
		exit 0
		;;
	"release download")
		tag=$3
		shift 3
		while [ "$#" -gt 0 ]; do
			case "$1" in
				-R) repo=$2; shift 2 ;;
				-n) name=$2; shift 2 ;;
				-D) dir=$2; shift 2 ;;
				*) echo "fake glab: unexpected argument $1" >&2; exit 1 ;;
			esac
		done
		[ "$repo" = https://example.test/group/sub/agent-overflow ] || { echo "fake glab: unexpected repo $repo" >&2; exit 1; }
		[ -d "$dir" ] || { echo "fake glab: open $dir/$name: no such file or directory" >&2; exit 1; }
		if [ -f "$AO_TEST_GLAB_RELEASES/$tag/$name" ]; then
			cp "$AO_TEST_GLAB_RELEASES/$tag/$name" "$dir/$name"
		else
			echo "no release assets found!"
		fi
		exit 0
		;;
esac
echo "fake glab: unexpected command $*" >&2
exit 1
EOF
chmod +x "$glab_bin/glab"
for tag in v0.0.1 v0.0.2; do
	mkdir -p "$glab_releases/$tag"
	cp "$noremote_dir"/* "$glab_releases/$tag"/
done
mkdir -p "$glab_releases/v0.0.3" "$glab_releases/v0.0.4"
cp "$noremote_dir/SHASUMS256" "$glab_releases/v0.0.3"/
cp "$bad_noremote"/* "$glab_releases/v0.0.4"/
gitlab_source=gitlab:example.test/group/sub/agent-overflow

# run_gitlab_install runs the installer with the fake glab and a private
# TMPDIR, and fails if the installer leaves anything in it.
run_gitlab_install() {
	gitlab_tmp=$TMP_DIR/gitlab-tmpdir
	rm -rf "$gitlab_tmp" "$glab_log"
	mkdir -p "$gitlab_tmp"
	status=0
	(
		PATH="$glab_bin:$PATH" TMPDIR="$gitlab_tmp" \
			AO_TEST_GLAB_LOG="$glab_log" AO_TEST_GLAB_RELEASES="$glab_releases" AO_TEST_GLAB_LATEST=v0.0.2 \
			run_wsl_install "$@"
	) || status=$?
	left=`ls -A "$gitlab_tmp"`
	if [ -n "$left" ]; then
		echo "ERROR: the installer left files behind:" >&2
		ls -A "$gitlab_tmp" >&2
		exit 1
	fi
	return "$status"
}

echo "==> WSL noremote from a GitLab project's latest release"
gitlab_out=`run_gitlab_install --wsl --noremote --source "$gitlab_source" --dry-run`
printf '%s\n' "$gitlab_out" | grep -q 'agent-overflow-wsl-noremote-amd64.exe' || {
	echo "ERROR: the gitlab: source did not install the noremote launcher" >&2
	printf '%s\n' "$gitlab_out" >&2
	exit 1
}
count=`grep -c '^api ' "$glab_log" || true`
[ "$count" -eq 1 ] || { echo "ERROR: the latest release was not resolved exactly once" >&2; cat "$glab_log" >&2; exit 1; }
count=`grep -c '^release download v0.0.2 ' "$glab_log" || true`
[ "$count" -eq 2 ] || { echo "ERROR: the files did not both come from the latest release" >&2; cat "$glab_log" >&2; exit 1; }

echo "==> WSL noremote from a GitLab release named by --version"
run_gitlab_install --wsl --noremote --source "$gitlab_source" --version 0.0.1 --dry-run >/dev/null
! grep -q '^api ' "$glab_log" || { echo "ERROR: --version still looked up the latest release" >&2; exit 1; }
count=`grep -c '^release download v0.0.1 ' "$glab_log" || true`
[ "$count" -eq 2 ] || { echo "ERROR: --version 0.0.1 did not download v0.0.1" >&2; cat "$glab_log" >&2; exit 1; }

echo "==> WSL noremote with the installer piped from glab"
run_piped_install() {
	PATH="$glab_bin:$PATH" AO_TEST_GLAB_LOG="$glab_log" AO_TEST_GLAB_RELEASES="$glab_releases" AO_TEST_GLAB_LATEST=v0.0.2 \
		WSL_DISTRO_NAME=TestDistro \
		AO_INSTALL_CMD_EXE="$fake_bin/cmd.exe" \
		AO_INSTALL_APPDATA="C:\\Users\\Test\\AppData\\Roaming" \
		AO_INSTALL_WSLPATH="$fake_bin/wslpath" \
		sh -s -- --wsl --noremote --source "$gitlab_source" --dry-run < "$ROOT_DIR/scripts/install.sh"
}
gitlab_piped=`run_piped_install`
printf '%s\n' "$gitlab_piped" | grep -q 'agent-overflow-wsl-noremote-amd64.exe' || {
	echo "ERROR: the piped installer did not install the noremote launcher" >&2
	printf '%s\n' "$gitlab_piped" >&2
	exit 1
}

# assert_gitlab_fails MESSAGE ARGS... runs a gitlab: install that must fail
# with MESSAGE on stderr.
assert_gitlab_fails() {
	message=$1
	shift
	gitlab_err=$TMP_DIR/gitlab.err
	if run_gitlab_install "$@" >/dev/null 2>"$gitlab_err"; then
		echo "ERROR: expected the install to fail: $*" >&2
		exit 1
	fi
	grep -q -- "$message" "$gitlab_err" || {
		echo "ERROR: expected \"$message\" from: $*" >&2
		cat "$gitlab_err" >&2
		exit 1
	}
}

echo "==> GitLab release without the launcher fails"
assert_gitlab_fails 'has no file named agent-overflow-wsl-noremote-amd64.exe' --wsl --noremote --source "$gitlab_source" --version 0.0.3 --dry-run

echo "==> GitLab release checksum mismatch fails"
assert_gitlab_fails 'checksum mismatch' --wsl --noremote --source "$gitlab_source" --version 0.0.4 --dry-run

echo "==> Malformed GitLab sources fail"
assert_gitlab_fails 'needs HOST/GROUP/PROJECT' --wsl --noremote --source gitlab:example.test/agent-overflow --dry-run
for bad_source in gitlab:example.test/group/../agent-overflow 'gitlab:example.test/group/agent overflow' gitlab:example.test//group/agent-overflow gitlab:example.test/group/agent-overflow/; do
	assert_gitlab_fails 'unsafe GitLab project' --wsl --noremote --source "$bad_source" --dry-run
done

echo "==> gitlab: source without glab fails"
no_glab_bin=$TMP_DIR/no-glab-bin
mkdir -p "$no_glab_bin"
for tool in sh dirname mktemp rm; do
	tool_path=`command -v "$tool"`
	ln -s "$tool_path" "$no_glab_bin/$tool"
done
ln -s "$TMP_DIR/tools/uname" "$no_glab_bin/uname"
no_glab_err=$TMP_DIR/no-glab.err
sh_path=`command -v sh`
if PATH="$no_glab_bin" WSL_DISTRO_NAME=TestDistro "$sh_path" "$ROOT_DIR/scripts/install.sh" \
	--wsl --noremote --source "$gitlab_source" --dry-run >/dev/null 2>"$no_glab_err"; then
	echo "ERROR: a gitlab: source without glab succeeded" >&2
	exit 1
fi
grep -q 'needs the GitLab CLI' "$no_glab_err" || { echo "ERROR: missing glab was not reported:" >&2; cat "$no_glab_err" >&2; exit 1; }

[ ! -e "$network_marker" ] || {
	echo "ERROR: the installer tried to download:" >&2
	cat "$network_marker" >&2
	exit 1
}

echo "install download smoke test passed"

#!/usr/bin/env sh
# release-service-smoke: download and SHA-256-verify the previous release's
# matching artifact, then run `make service-artifact-smoke` from that baseline
# to the candidate artifact (docs/architecture/serve-mode.md).
#
#   scripts/release-service-smoke.sh --version VERSION --asset ASSET \
#       --candidate PATH [--previous TAG] [--cache-dir DIR]
#
# Skips cleanly (exit 0 with a notice) when no previous release exists, when
# the previous release matches VERSION, or when its SHASUMS256 does not publish
# ASSET. Fails non-zero on missing arguments, checksum mismatch, or a failing
# smoke run.
set -eu

ROOT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)

version=
asset=
candidate=
previous=
cache_dir="$ROOT_DIR/bin/releases"

while [ $# -gt 0 ]; do
	case $1 in
	--version) version=$2; shift 2 ;;
	--asset) asset=$2; shift 2 ;;
	--candidate) candidate=$2; shift 2 ;;
	--previous) previous=$2; shift 2 ;;
	--cache-dir) cache_dir=$2; shift 2 ;;
	*) echo "release-service-smoke: unknown argument $1" >&2; exit 2 ;;
	esac
done

if [ -z "$version" ] || [ -z "$asset" ] || [ -z "$candidate" ]; then
	echo "usage: scripts/release-service-smoke.sh --version VERSION --asset ASSET --candidate PATH [--previous TAG] [--cache-dir DIR]" >&2
	exit 2
fi
if [ ! -f "$candidate" ]; then
	echo "release-service-smoke: candidate artifact does not exist: $candidate" >&2
	exit 2
fi

case "$candidate" in
/*) ;;
*) candidate="$(CDPATH='' cd -- "$(dirname -- "$candidate")" && pwd)/$(basename -- "$candidate")" ;;
esac

repo=${GH_REPO:-}
if [ -z "$repo" ]; then
	repo=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
fi
if [ -z "$previous" ]; then
	previous=$(gh release view -R "$repo" --json tagName --jq .tagName 2>/dev/null || true)
fi
if [ -z "$previous" ]; then
	echo "==> skipping service-artifact-smoke: $repo has no previous release"
	exit 0
fi

prev_version=${previous#v}
cand_version=${version#v}
if [ "$prev_version" = "$cand_version" ]; then
	echo "==> skipping service-artifact-smoke: previous release $previous matches candidate version $cand_version"
	exit 0
fi

dir="$cache_dir/$previous"
mkdir -p "$dir"
if [ ! -f "$dir/SHASUMS256" ]; then
	echo "==> downloading SHASUMS256 of $previous from $repo"
	gh release download "$previous" -R "$repo" -D "$dir" -p SHASUMS256
fi

sum_line=$(awk -v asset="$asset" '$2 == asset || $2 == ("./" asset) { print; exit }' "$dir/SHASUMS256")
if [ -z "$sum_line" ]; then
	echo "==> skipping service-artifact-smoke: $previous does not publish $asset"
	exit 0
fi

baseline="$dir/$asset"
if [ ! -f "$baseline" ]; then
	echo "==> downloading $asset of $previous from $repo"
	gh release download "$previous" -R "$repo" -D "$dir" -p "$asset"
fi

verify_sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum -c -
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 -c -
	else
		echo "release-service-smoke: neither sha256sum nor shasum is installed" >&2
		return 1
	fi
}

if ! (cd "$dir" && printf '%s\n' "$sum_line" | verify_sha256); then
	rm -f "$baseline"
	echo "release-service-smoke: SHA-256 verification failed for $asset of $previous" >&2
	exit 1
fi

case "$asset" in
*.zip) ;;
*) chmod +x "$baseline" ;;
esac

echo "==> running service-artifact-smoke: $previous ($asset) -> $cand_version"
cd "$ROOT_DIR"
AO_SERVICE_SMOKE_BASELINE="$baseline" \
AO_SERVICE_SMOKE_CANDIDATE="$candidate" \
	"${MAKE:-make}" service-artifact-smoke

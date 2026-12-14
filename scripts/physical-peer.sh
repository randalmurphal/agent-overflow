#!/usr/bin/env bash
# Manual two-computer test. Never called by a test suite.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ $# != 3 || ( $1 != serve && $1 != join ) ]]; then
    echo "usage: $0 serve LOCAL_IP VIEWER_IP | join LOCAL_IP OWNER_IP:PORT" >&2
    exit 2
fi

commit=$(git rev-parse HEAD)
changes=$(git status --porcelain)
if [[ -n "$changes" ]]; then
    echo "Use a clean checkout to test a specific commit." >&2
    exit 2
fi

run=$(mktemp -d "${TMPDIR:-/tmp}/ao-peer.XXXXXXXX")
run=$(cd "$run" && pwd -P)
trap 'rm -rf -- "$run"' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
make physical-peer-build PEER_OUTPUT="$run/peer.test"
echo "Testing $commit"
cd internal/app
TMPDIR="$run" "$run/peer.test" -test.run '^TestPhysicalPeer$' -test.timeout=4m -test.v \
    -physical.local="$2" "-physical.$1=$3"

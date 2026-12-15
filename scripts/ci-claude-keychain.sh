#!/bin/bash
# Use a disposable default and search list. security can silently fall back
# to the default when an explicit keychain path cannot be opened.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted && ${RUNNER_OS:-} == macOS ]] || exit 1

old_default=$(security default-keychain -d user | cut -d '"' -f 2)
old_list=()
while IFS= read -r path; do
  old_list+=("$path")
done < <(security list-keychains -d user | cut -d '"' -f 2)
[[ -n "$old_default" && ${#old_list[@]} -gt 0 ]]
dir=$(mktemp -d "$RUNNER_TEMP/ao-keychain.XXXXXX")
keychain="$dir/scratch.keychain-db"
password=$(uuidgen)
security create-keychain -p "$password" "$keychain"
cleanup() {
  local status=$?
  security list-keychains -d user -s "${old_list[@]}" || status=1
  security default-keychain -d user -s "$old_default" || status=1
  security delete-keychain "$keychain" || status=1
  rmdir "$dir" || status=1
  exit "$status"
}
trap cleanup EXIT
security unlock-keychain -p "$password" "$keychain"
security list-keychains -d user -s "$keychain"
security default-keychain -d user -s "$keychain"
[[ $(security default-keychain -d user | cut -d '"' -f 2) == "$keychain" ]]
[[ $(security list-keychains -d user | cut -d '"' -f 2) == "$keychain" ]]
USER="ao-ci-$(uuidgen)" bin/ao-netns go run -trimpath ./internal/provideraccounts/testdata/keychain

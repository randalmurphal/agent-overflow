#!/bin/bash
# Use a disposable default and search list. security can silently fall back
# to the default when an explicit keychain path cannot be opened.
# shellcheck disable=SC2006 # backquotes after the handlers: internal/repotest/shell_signals_unix_test.go
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted && ${RUNNER_OS:-} == macOS ]] || exit 1

old_default=$(security default-keychain -d user | cut -d '"' -f 2)
paths=$(security list-keychains -d user | cut -d '"' -f 2)
[[ -n "$old_default" && -n "$paths" ]]
old_list=()
while IFS= read -r path; do
  old_list+=("$path")
done <<< "$paths"

dir=$(cd "${RUNNER_TEMP:?}" && pwd -P)
username="ao-ci-$(uuidgen)"
keychain="$dir/$username.keychain-db"
password=$(uuidgen)
cleanup() {
  local status=$?
  security list-keychains -d user -s "${old_list[@]}" || status=1
  security default-keychain -d user -s "$old_default" || status=1
  security delete-keychain "$keychain" || status=1
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
security create-keychain -p "$password" "$keychain"
security unlock-keychain -p "$password" "$keychain"
security list-keychains -d user -s "$keychain"
security default-keychain -d user -s "$keychain"
[[ `security default-keychain -d user | cut -d '"' -f 2` == "$keychain" ]]
[[ `security list-keychains -d user | cut -d '"' -f 2` == "$keychain" ]]
# Seed a native split login independently of the adapter under test.
fixtures=internal/provideraccounts/testdata/keychain
read -r sealed < "$fixtures/sealed.txt"
read -r primary < "$fixtures/primary.json"
security add-generic-password -a "$username" -s "Claude Code-credentials-overflow-a" -w "$sealed"
security add-generic-password -a "$username" -s "Claude Code-credentials" -w "$primary"$'\n'
USER="$username" bin/ao-netns go run -trimpath ./internal/provideraccounts/testdata/keychain

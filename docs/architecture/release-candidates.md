# Test a candidate, then publish its bytes

`Release build` has two separate paths. A manual run builds all desktop/server
artifacts and the signed Android APK, runs the
[release upgrade check](release-upgrade-check.md) with the Linux headless
candidate against the newest release's published corpus, runs the supervised
service artifact smoke (`scripts/release-service-smoke.sh`, which drives
`make service-artifact-smoke`, skipping cleanly only when no previous release
exists, the previous release matches the candidate version, or its `SHASUMS256`
omits that platform asset) from the newest published release to the
candidate on both Linux (`upgrade-check`) and macOS (`macos`), packages the
artifacts with installation assets and the migrated corpus
(`upgrade-corpus.tar.zst`), and uploads `agent-overflow-release-<version>`.
It creates no tag or release. Download that artifact from the successful
Actions run to test production builds. The APK uses the persistent signing
key, so it upgrades earlier signed installs.

Before dispatch, commit synchronized version metadata and run the local release
gates. The workflow's optional version input must match those committed files.
The candidate includes `CANDIDATE.json` identifying the repository, exact commit,
version, workflow run and attempt; `SHASUMS256` covers it and every install asset.
Record which run you tested. Candidates are retained for 90 days, subject to the
repository's Actions retention limits.

When ready to publish, create and push `v<version>` at **that exact tested
commit**. The tag workflow runs only promotion; platform build jobs are skipped.
It finds successful manual runs of this workflow for that commit and selects
the single remaining, unexpired artifact for that version. It verifies GitHub's
immutable artifact SHA-256 before extraction, the exact expected file set, the
candidate provenance, and every file checksum. It also refuses a run whose
attempt/status changed during the download. Then it publishes those same files,
including the provenance and checksums, without rebuilding or repackaging.
The published release remains write-once; retries refuse an existing release.

Promotion fails rather than guessing when:

- No eligible artifact exists, or retention expired: build and test a new manual
  candidate for that commit/version, then rerun the failed promotion workflow.
- Multiple eligible candidates remain: the error lists run IDs. Keep the tested
  candidate artifact and explicitly delete the unwanted packaged candidate
  artifacts in Actions, then retry. Promotion never deletes candidates itself.
- Metadata, hashes, archive contents or run provenance disagree: investigate the
  failed check; do not regenerate checksums to make the saved candidate pass.

A newer source commit needs its own candidate and testing.

Linux artifacts must start on glibc 2.34 (`GLIBC_FLOOR` in
`scripts/release-common.sh`); the build fails on one that requires newer. The
requirement follows the build machine's compiler, so the Linux and WSL job
names its runner image version. Moving that pin or the floor decides which
distributions a release supports.

The promotion script requires Node, `gh`, and `unzip` on the Linux workflow runner.
`node --test scripts/release-candidate.test.mjs` exercises selection, exact-byte
promotion and failure paths with a fake GitHub API and local archives; it neither
contacts GitHub nor publishes. The package job runs it before uploading a
candidate. Go workflow contract tests keep tags out of the build/package jobs.

## Android build numbers

`scripts/sync-release-version.sh` advances `mobile/shell-build.txt` by 10,000
when the version changes. This reserves space for main APKs before the next
stable release, even if the release branch starts at an earlier commit.
Promotion checks the increment against the latest stable tag. Keep the
release bump when merging back to main. Use plugin capability
checks for new native features. A minimum shell build inside this range
cannot be advertised by a backend that still embeds the prior release code.

After successful push CI on main, `android-main.yml` compares the native
inputs with the label of the highest published APK. Changes, including a
release bump, produce a build numbered one above the release code plus
the first-parent distance from that bump. A separate job signs it with
the release key and keeps the three newest APKs on the `android-main`
prerelease. Desktop releases and stable Android APKs still use tested
candidates.

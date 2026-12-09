# components/settings/

Settings presents frontend preferences, computer-owned configuration, provider
accounts, themes, notifications, remote access, and device pairing. The owning
store performs reads and writes; pages bind controls to that owner.

## Controls and navigation

- Decide ownership before adding a control. Frontend preferences stay local to
  this client; provider and backend settings belong to the selected computer.
- Reconcile saved values from the write response. Keep errors visible beside the
  control and do not silently restore an old value after failure.
- Controls with enable and disable modes must clear state created by the prior
  mode. Test on-to-off, off-to-on, repeated save, and teardown.
- Register sections and deep links through the shared settings navigation. A
  deep link must select the target computer and section before focusing a
  control.
- Compact settings is a stack: section rail, then page. Preserve the rail and
  page while navigating and keep every control within the viewport.

Notification permission, native capability, and app preference are separate
states. Show the platform result and retain a denied or unavailable outcome;
do not present an enabled toggle when delivery cannot occur.

Provider pages remain provider-specific. Account, model, MCP, and login controls
route to their owning computer and respect caller scope. Do not infer capability
from layout or from another provider's fields.

## Issues pages

A per-project Issues page (Status groups, Fields, Starting work, Points and
credit, Time, Agents) is a body on `TrackerProjectSettings.svelte`, which picks the project
(`TrackerProjectSelect.svelte`, the page's computer's projects), holds
the project's tracker setup (`stores/trackerSetup.svelte.ts`) while it
shows it, and says what every page says the same way: the tracker gate,
a setup that cannot be read, a section a newer version saved, and a
save that lost or failed. A page adds what else it holds (statuses,
boards, fields) and saves through the frame's `save`, which goes through
`editTrackerSetup`. A change a ticket or the Start work form also makes
goes through their rule (`withTicketPin`,
`stores/startWorkDefaults.ts#withStartWorkDefaults`), never a copy.

## Pairing and remote computers

Pairing displays secrets only in the intended setup surface. Do not place
invitations, tokens, grants, or credentials in browser storage, diagnostics, or
copied error details. Pairing and removal errors remain visible and name the
affected computer.

Before changing computer nickname fields or visibility, read
[`decisions.md`](../../../../../docs/decisions.md#decisions-still-required).

SSH setup is a guided capability check, not an alternate transport. Validate
host input, surface command failures, and keep generated commands free of
secrets that do not need to appear.

A build without remote access (`transport/buildVariant.ts`) offers none of
this. Mark a page or field that only serves other computers `remote: true` in
`stores/settingsSections.ts` or `fields.ts`, and gate a remote-only block on a
page that stays on `remoteAccessAvailable()`. Rail, search and deep links read the filtered
views (`settingsSectionGroups`, `settingsFields`, `settingsSectionAvailable`).

A hint that names assistants carries its wording without them as
`assistantsOffHint` in `fields.ts`; the page renders `settingsFieldHint`
with its computer, which reads it while that computer has assistants off.
`settingsFields`, for rail and search, reads it while no attached computer
has them on.

## Experimental features

Unfinished or unvetted features are gated by flat top-level `TierUser`
boolean keys in `internal/settings` that default to `false` (no `omitempty`,
so `computerHasSetting` detects older releases). List each toggle in
`EXPERIMENTAL_FEATURES` in `ExperimentalSettings.svelte` and register its
field in `fields.ts`; hide feature-specific Settings pages with `requires` in
`stores/settingsSections.ts`. Moving a toggle to another Settings page requires
no schema migration, and graduating a feature off a toggle uses the standard retired-key
path in `internal/settings`.

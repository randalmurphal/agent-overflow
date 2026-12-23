# internal/provideraccountapp/

`Manager` owns managed provider-account selection, credential stores and
fingerprints, audit, provider-specific reconcile locks, login and removal,
external-login reconciliation, organization enrichment, transfer validation,
and credential-committing usage refresh.

Keep each lock with all of its wards. `internal/app` owns live provider
sessions and implements `SessionGateway`; sends hold a `SelectionLease`
across provider writes, so account activation occurs wholly before or after
the write. A text-generation CLI is a credential use (`credentialuse.go`) for
its whole run. Every path that changes the selected account calls
`selectionChanging` under the reconcile lock once it has decided to change it
and before it reads the outgoing canonical credential or replaces it; it ends
every running use, and none is admitted until the lock is released. A refused
or declined change stops nothing. The store refuses a selection change while a use is
alive. Rate-limit persistence and emission enter through narrow
`providerlifecycleapp` ports.

## Credential operations

- Call `Deps.BeginWork` before any account or reconcile lock. Login transfers
  the lease to its session driver and releases it after process teardown and
  credential cleanup on every exit path. Switch, removal, probe, reconcile,
  transfer validation, and usage refresh retain admission through the complete
  transaction.
- `loginsession.go` owns one live login per provider. Its registry lock is a
  leaf: take no Manager lock and publish nothing while holding it.
- Provider login is asynchronous state projected on `provider:login`.
  `StartProviderLogin`, `ListActiveProviderLogins`,
  `SubmitProviderLoginCode`, and `CancelProviderLogin` address the same
  session. Submit and cancel need no second admission lease.
- A rejected Claude callback consumes that CLI attempt. Start a fresh
  `claude_authenticate` flow and publish its new URL.
- A Codex device flow may complete on another screen. Correlate completion by
  `loginId` through projected state rather than a blocking return.
- Each attempt owns one provider process and closes it on success, failure,
  cancellation, or replacement. Every run ends in `finishLoginRun`: a
  teardown that fails is audited on every exit as what failed (the process
  close, or the temporary home's removal), and a failed sign-in shows that
  failure after its own sentence, each within its own bound.
- Adoption (`adoptLogin`) runs on the sign-in's context: the probe of the
  temporary home and the identity requests stop at a Cancel or the time
  limit, and a step that failed because the sign-in ended reports that end.
  Its commit point is under the reconcile lock, before `selectionChanging`
  and any write: a sign-in that ended before it saves nothing, and one past
  it is saved whole and reported.
- Adoption lands a login by its identity and never switches: a saved account
  is renewed in its slot, a new one is appended. Only a login for the selected
  account, or the first login when none is selected, replaces the canonical
  credential. Reconciliation of an outside login does switch, because every
  provider process follows the canonical credential.
- Every route that changes the selected account (switch, removal, outside
  login, a probe that adopts one) calls `applySelection` with the account it
  left, after releasing `mu`. Auto-switch attributes refusals from it.
- Every adoption reports its outcome as a `SignIn` (added, renewed,
  switched). A credential change that is none of these, a token rotation or a
  boot re-adoption, publishes nothing. Renewal is a later Claude refresh
  deadline; Codex cannot tell a renewal from a rotation.
- Build login and probe environments from the same layers: configured user
  environment, boot-mode overrides, then the isolated provider-home pin.
  Endpoint configuration is part of account identity.
- The canonical record (`recorded.go`) is the one proof, for every managed
  provider, that canonical bytes are the selected account's login; only a
  credential identified or activated as that account's is recorded. Beside
  it is the verdict on a canonical login reconciliation identified and could
  not attribute to one saved account (`unresolvedLoginError`), keyed by the
  credential's digest and the saved identities: another credential, a
  changed identity or a removal forgets it. Until then no reconciliation
  identifies those bytes again, every reading and spend of the selected
  account answers with its sentence, a send is refused with it before
  anything is dispatched (`ReconcileBeforeSend`), and automatic switches
  are refused. A manual switch, removal or sign-in proceeds without saving
  the unresolved login.
- One resolver (`resolveObservedLoginLocked`) attributes an unrecorded
  canonical login of any managed provider, for reconciliation and for the
  selected Claude refresh. An account saved without an email takes an
  observed login, named or not, only while nothing the login carries
  contradicts it (`blankEmailAccountTakes`, also session attribution's
  rule). An email several saved accounts share, with no organization named,
  is nobody's for certain. An Antigravity login is named locally by the
  email its credential carries (`id_token_email`) without sending its OAuth
  token over HTTP.
- A usage reading of any managed provider, or a Codex spend, of the selected
  account whose canonical credential is not the recorded one reconciles
  first (`reconciledUsageStart`), under the lock it already holds, and runs
  on exactly the credential reconciliation accepted: an account no longer
  selected is read from its slot, and a spend of it is refused unsent.
  Antigravity is single-account (`AccountModeSingle`): it never writes saved
  slots, never allocates isolated ephemeral homes, and refuses switch,
  reorder, removal, and auto-switch operations; its usage is read through
  `agy -p /usage --output-format json` on the canonical home without sending
  OAuth tokens over HTTP, and in-app sign-in runs `agy acp --login` directly
  on the canonical home only when no valid native login is active. The commit
  lands a selected reading's slot write and record only for the recorded
  credential (`commitProviderUsageRefreshLocked`). A Codex rotation is
  placed only by the credential store's settle, live and at boot; the commit
  learns where it went.
- A saved slot whose credential carries another identity than its account
  (`savedLoginOfAnotherAccount`; what a credential carries is
  `credentialIdentity`: a Codex workspace, an Antigravity email, nothing for
  Claude) is never read or activated: a reading of an account that is not
  selected and a switch refuse it before anything runs or is written,
  auto-switch reads that refusal as an account that needs a sign-in
  (`IsNeedsLogin`), and removal passes over it when it picks the
  replacement.
- The selected Claude refresh starts the CLI only while the canonical store
  still holds the credential the reading was admitted on. A sign-in landing
  between that check and the CLI's own refresh cannot be excluded: the
  CLI's lock is its own while it runs, so the refreshed credential is judged
  by the resolver. A saved Claude slot that already holds another account's
  login is not detected; its bytes name nobody without a profile request.
- `provider:account` carries the selected account only, which every client
  shows as the one in use. Any other card's change publishes the listing
  (`provider:account_listing`).
- Transfer validation uses a fresh provider-specific probe under the reconcile
  lock. Display caches never prove that the destination can accept ownership.
  Successful probes adopt credential rotation through the normal transaction.

A dedicated account's bind, removal and boot settle hold the provider's
dedicated lock (`dedicated.go`), taken after `BeginWork` and never with the
reconcile lock or `mu`; the caller's thread locks come before it, and
nothing under it takes one. Work that runs on a dedicated login holds a use
of the account (`UseDedicatedHome`, `dedicated_hold.go`); a removal holds
the account, refusing new uses and waiting for those in flight, marks it
removed, ends its sessions through its caller, waits for the ones another
path is closing, and deletes its login. Each Claude session and each
Codex app-server holds its account from spawn until exit. Dedicated Codex
connections share only within one account and login generation. Removal
drains that account's connections before waiting for exit. While a process may still run on the login,
the login stays and the removal reports it. A removed account's home is deleted only when no thread names
it; removing it again, or the boot settle, finishes a removal that stopped
after its mark. A dedicated sign-in runs the same driver and temporary home
as a pooled one; `landLogin` sends it to `installDedicatedLogin`
(`dedicated_login.go`), never to `adoptLogin`. Its identity comes from the
login's own bytes (the Claude profile, the Codex id token) and needs both
email and organization or workspace. A new account is reserved, created, written and read back, then
saved; signing in again holds the account and takes only a login of the
same identity. A dedicated account's usage is read with its own login,
under a use of the account (`ReadDedicatedUsage`); it never refreshes, an
expired token or a 401 reports the reading stale, and its Keychain read is
bounded and ends with the read's context.

Tests use `kerneltest.IsolateSpawns`, temporary provider homes, and explicit
mock executables for native login flows.

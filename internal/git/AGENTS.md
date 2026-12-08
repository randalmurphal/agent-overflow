# Git integration

This package owns repository status, branches, worktrees, commits, and remote
operations used by the app. Keep process execution and parsing here; project
discovery belongs in internal/gitroot, diff rendering in internal/gitdiff, and
filesystem invalidation in internal/gitwatch.

## Contracts

- Invoke Git with explicit argument vectors and repository context. Do not build
  shell commands or depend on the user's shell startup files.
- Treat paths and refs as data. Use -- before pathspecs, validate ref names with
  Git, and preserve spaces, newlines, non-ASCII text, and leading dashes.
- Parse machine output intended for machines. Prefer NUL-delimited formats and
  explicit encodings over localized, column-oriented display output.
- Keep reads cancellable and bound output where callers do not need the whole
  stream. Include stderr and the operation in errors without exposing secrets.
- Mutations serialize through the repository lock. Report partial failure when
  a required follow-up read or filesystem operation fails after Git exits.
- Do not infer repository identity from a directory prefix. Linked worktrees and
  submodules require Git's common-dir and top-level answers.
- Preserve the distinction among no repository, an empty result, and a failed
  Git command. Callers use those states differently.
- Redact credentials in remote URLs from logs and user-facing errors.
- A clone by verified identity (`clone.go`) reads the repository by its
  numeric ID through an admitted forge host, builds the HTTPS URL from that
  host and the forge's validated path, and clones with
  `GIT_ALLOW_PROTOCOL` limited to that transport, the address mapped to
  itself so no shorter `insteadOf` rule moves it (a rule it cannot outrank
  is refused after `ls-remote --get-url`), no hooks, no template, no
  submodules and no credential prompt. The URL never leaves this computer. An isolated Core
  serves the clone from the harness origin (`AddIsolatedCloneOrigin`).

Git run over content another computer chose (a hosted workflow checkout,
its branches, and the handoff refs a sender pins and adopts) is inert
(`inert.go`): no global or system configuration, hooks and fsmonitor off, and
every filter driver the repository configures emptied.

Every `git worktree` command runSpec runs holds a process-wide lock per
repository common dir (`worktree_admin_lock.go`), because Git dies reading a
linked worktree's admin directory that a concurrent add has not finished.
A worktree attach or create also holds an outer per-repository lock across
its branch checks, branch creation, add and undo, and adds the worktree
locked with a reason unique to the attempt; a failed add removes only the
registration carrying that reason, so another process's checkout survives.
A cut reports the commit it made its branch at, read before the checkout's
hook runs. Undoing a cut that succeeded goes through `UndoCut`, under the
same outer lock: the checkout is removed without force, and the branch only
while it still points there and nothing has it checked out; what stays is
returned as `CutKept`.
Worktree operations confirm the target through Git before removing or reusing
it. Never recursively delete a path merely because it appears under a project
directory. Keep main-worktree resolution and stale registration rules in
internal/gitroot.

GraphQL documents are package-level `forgeapi.Document` values named
for their forge (`github...`, `gitlab...`), built with
`forgeapi.NewDocument`, the only kind `Client.GraphQL` sends. Building
one registers it, and `graphql_schema_test.go` validates every
registered document against the checked-in forge schemas (refreshed
with `make forge-schemas`) and refuses deprecated selections. It also
refuses a `NewDocument` call outside a package-level var, since a
document built later would be sent unchecked. When two inline fragments
select one name with different types, alias one side. Test forges'
answers are checked against the document's shape too
(`checkGraphQLAnswer`).

Tests use real temporary repositories for Git semantics. Parser fixtures cover
malformed and cross-version output, but mocked command success cannot prove
worktree, index, ref, or quoting behavior.

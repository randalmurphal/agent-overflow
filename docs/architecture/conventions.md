# Engineering conventions

Read the section relevant to the code being changed. Root instructions
cover project-wide quality requirements; area guides identify local
contracts. [Change guide](how-to.md) routes common cross-area tasks, and
[Documentation maintenance](documentation.md) governs guides and comments.

## Code organization

Split code by cohesive ownership, separating pure math where useful and deleting
unneeded machinery. Keep the owner, callers and tests aligned after a split.

Use names that describe actual effects. A `parse` or `build` helper should
not hide I/O; a persistence operation should make its write visible in the
API. Avoid positional arguments with indistinguishable meanings when a typed
input would prevent mistakes.

A Go `switch` over an enum names every constant of the enum, and `default`
covers only values outside them: the `exhaustive` linter fails a switch that
leaves one out, so a new constant is decided at every dispatch. Code that
picks a few constants out and treats the rest alike uses `if`.
`.golangci.yml` lists the exempt types.

A function a test replaces is injected, never a package-level variable the
test assigns: such a swap keeps every test that makes it serial and leaks
into the rest of the package. Put it on the owning struct as a field that
falls back to the production implementation when nil, or pass it to an
unexported function the exported one calls with the production value.
`internal/treecheck`'s `PackageHookVarsDoNotGrow` freezes the package-level
function variables that remain.

A diagnostic or harness switch read from the environment is named in
`internal/diagenv` and read through `diagenv.Value`. Any other variable a
package needs comes from its caller or an injected lookup. Outside the boot
modes, `internal/shellenv` and `diagenv`, `RawEnvReadsDoNotGrow` budgets the
remaining `os.Getenv` and `os.LookupEnv` references per file.

### Compatibility shims

Code kept only so an older install or client keeps working, such as a
settings key promoted out of its old tier, carries
`//ao:compat-expire vX.Y.Z` on the line that holds it: the release two
past the first release that ships the change, by which the shim is
deleted. `CompatShimsHaveNotExpired` (Go) and
`TestFrontendCompatShimsHaveNotExpired` (frontend sources) fail once
`build/config.yml`'s version reaches it, a prerelease of that version
included. Decoders for history persisted on disk and the wire and
connection compatibility older peers rely on are not shims and carry no
expiry.

## Errors and resource ownership

Return errors with enough operation context for the caller to handle them.
Use `%w` when callers need to inspect the underlying error with `errors.Is`
or `errors.As`; otherwise expose only the intended error contract. Keep
private diagnostic details separate from client-visible messages.

Expected failures from user input, files or providers return errors.
Reserve panics for programmer errors. Continuing after a failure requires
explicit handling and an observable result, not an empty catch or ignored
return value.

Give each goroutine, listener, timer, map and cache an owner and lifetime.
Cleanup must cover success, failure, cancellation and repeated close. A
cancelled waiter must release its own registration without cancelling shared
work another caller still needs. Put non-obvious ownership contracts on the
owning API; do not add a guide entry for each resource.

## Tests

Use synchronization that observes the event being tested. Prefer channels,
`testing/synctest` or injected clocks to fixed sleeps and polling. JavaScript
timer-driven unit tests use fake timers. A timeout bounds a test; it does not
prove the operation completed. Test-only callbacks or clocks should be
introduced only when a suitable existing observation point is unavailable.
macOS assesses an executable on its first exec, which takes from 150ms to
over a second for a script a test has just written. Write mock executables
with `internal/testutil/mockexec`, run such a script with `/bin/sh`, or start a
deadline once the script reports that it is running. A test that needs the
executable's own bytes (a copied binary, a file whose content, size or mode it
reads) writes it with `mockexec.WriteFile` or `mockexec.CopyFile`, which
replace what is at the path and hold process starts off while the new file is
open for writing (`procutil.InstallExecutable`, `CopyExecutable`): a child a parallel test forks
then keeps the file busy, and running it fails with "text file busy".
`internal/treecheck`'s `EveryTestExecutableIsWrittenWithForksHeldOff` fails
any other write of an executable in test code.

Use temporary roots and explicit fixtures. Tests must not depend on shared
machine state. Session-capable fixtures follow
[provider isolation](../../internal/kerneltest/AGENTS.md).

Test state transitions as well as steady states: repeated calls, enable then
disable, replacement during pending work, cancellation and late completion.
For a bug fix, choose assertions that fail for the original defect. For a
shared API change, cover affected callers and rejected inputs. Match the
validation environment to the claim: a DOM emulator does not establish
browser layout, scroll geometry or native webview behavior.

## SQL and persistence

Use bound parameters for values. Keep projections narrow, especially when
rows carry large payloads. Choose indexes for actual query predicates and
ordering; verify important plans rather than adding an index to every column.

Put durable integrity rules in the schema when SQLite can enforce them.
Shipped migrations are immutable. Migration tests must show that the intended
schema change took effect and preserve supported existing data. Connection,
restore and history rules belong to the
[store documentation](../../internal/store/AGENTS.md).

## Performance

Identify the work caused by an update: parsing, allocation, query count,
subprocesses, derived state and rendering. Update only affected units when
data streams. Bound queues and retained state at their owning lifetime, and
avoid reading full payloads to calculate previews.

Measure changes in the runtime where the claimed improvement matters. Keep
functional behavior and the applicable
[performance decisions](../decisions.md#performance-and-memory) intact.

## Frontend conventions

Svelte reactive state belongs in `.svelte.ts`; pure helpers use `.ts`.
Derive values in the script and keep templates focused on rendering. Follow
the [frontend guide](../../frontend/AGENTS.md) for shared components, state
ownership and styling, and [Development](development.md#generated-artifacts)
when changing generated bindings or build inputs.

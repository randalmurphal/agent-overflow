# `internal/stringsx`

Small, dependency-free string helpers shared across packages. Keep functions general, allocation-conscious, and explicit about byte versus rune limits.

`ClipRunes` and `TailRunes` cut to a byte budget on rune boundaries;
`TruncateRunes` cuts to a rune count and appends the caller's marker. `SkipANSIEscape` returns just past a recognized
escape and resumes after the ESC on an unterminated CSI or OSC so it does not
swallow following text. `FoldForFind` is the find bar's match rule (the CI log
search and a pane's thread find); the frontend's `foldFindText` implements it
too, so change both together with the shared vectors in
`frontend/src/test/fixtures/findVectors.json`. Both fold by one checked-in table
generated from package `unicode` (`findfold_table.go`, which `make constgen`
restates as `frontend/src/lib/generated/findFoldTable.ts`); after a Go upgrade
moves the Unicode version, regenerate it with `FIND_FOLD_TABLE_UPDATE=1 make
go-test GO_TEST_PKGS=./internal/stringsx`, then run `make constgen`. Add helpers here only when
more than one package needs the same semantics.

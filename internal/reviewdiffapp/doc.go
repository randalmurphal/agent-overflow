// Package reviewdiffapp owns the review diffs one backend holds open for
// its clients: the connection-tied diff handles that ReadReviewDiff reads
// past an Open*Diff's first chunk, the files records each git-backed open
// pins in the background for its file reads, the worktree snapshot
// directory both use, and the image store that serves review diff, edit
// and git blob images through the ticketed image route.
//
// internal/app keeps the bound methods as forwarding shims: it resolves
// the workspace and the sides of each Open*Diff, builds the edits diffs and
// resolves an edit's snapshot, and hands the rest here. See
// docs/architecture/review-diff-streaming.md.
package reviewdiffapp

# Application directories

This package provides the shared fallback for the app-managed directory root.
Boot-time settings and the offline CLI must resolve through it so they agree
with the application.

It also owns the private modes for what the app writes (`PrivateDirPerm`,
`SensitiveFilePerm`). `EnsurePrivateDir` creates a directory and repairs a
looser mode; `ChmodSensitiveFile` tightens a regular file and leaves a symlink
or other entry alone. A caller that must refuse a symlinked directory checks
before calling.

Keep flags and overrides out of this package. Callers own explicit data-root
semantics and the policy for resolution failure.

# Appearance asset watchers

This package watches flat theme, working-sprite, sound, prompt, and installation-name
directories. The private core owns the fsnotify watch, directory re-arming,
and self-write suppression; `internal/fswatch` owns the debounce, the emit and
`Close`; concept-specific types own filename policy.

Do not expose watcher internals or block the event loop on consumers. Directory
removal, recreation, and atomic replacement must continue to re-arm correctly.
Theme and sound suppression is a bounded window around app-owned writes. The
prompt watcher does not suppress: the app writes a prompt file only to create
or delete an entry, and the reload that echo causes changes nothing. The
device-name watcher does not suppress its own write because its debounced
event propagates to peers.

`Libraries` owns the configDir-rooted theme, working-sprite, sound and
keybindings services, boots their directories, arms the first three
watchers, brackets the app's theme and sound writes with suppression, and
closes the watchers. It reports changes through a `Changed(Kind)` callback;
internal/app projects each kind onto its event channel.

Application lifecycle, event channels, and degraded-startup reporting remain in
internal/app.

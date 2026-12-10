// Package assetwatch live-reloads flat client-asset directories while
// suppressing events caused by the app's own atomic writes. Libraries
// owns the configDir-rooted asset services and their directory watchers.
package assetwatch

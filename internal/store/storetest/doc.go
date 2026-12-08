// Package storetest hands tests a migrated SQLite store copied from the
// store's in-memory migrated image (store.NewScratchFromTemplate,
// store.WriteMigratedTemplate), so a package with hundreds of store-backed
// tests replays the migration chain once instead of once per test, and a
// test process that clones nothing replays it not at all.
//
// internal/store's own tests clone a seeded image built in store_test.go,
// since that file is package store and a helper package importing store
// cannot be imported back by it.
package storetest

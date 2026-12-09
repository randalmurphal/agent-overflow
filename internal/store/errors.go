package store

import "database/sql"

// ErrNotFound is the error a store read or write returns, wrapped or bare,
// when the row it names does not exist. It is sql.ErrNoRows itself, so
// every not-found error from this package matches it with errors.Is.
// Code outside internal/store checks errors.Is(err, store.ErrNotFound)
// and does not import database/sql; treecheck's DatabaseSQLBoundary keeps
// that import to the packages that run SQL themselves.
var ErrNotFound = sql.ErrNoRows

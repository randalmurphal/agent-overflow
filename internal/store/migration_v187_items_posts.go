package store

// Migration v187 gives items its posts column (posts_rows.go): 0 for an
// ordinary row, 1 for a row of a posts turn, 2 for a post. Every stored
// row is ordinary, which the default says without reading or rewriting
// a row: the column has no CHECK, so ADD COLUMN only edits the schema.
// Imported history (import_history_items) has no column: its rows read 0.
//
// The column is part of what a read returns and of what a fork shows, so
// the item revision trigger fires on its write and the shown-history guard
// refuses its change (itemRevUpdateColumns, itemContentChangedSQL). Both
// triggers are reinstalled with it; their bodies are otherwise unchanged.
const itemsPostsMigrationVersion = 187

var itemsPostsV187SQL = `
ALTER TABLE items ADD COLUMN posts INTEGER NOT NULL DEFAULT 0;

DROP TRIGGER trg_items_rev_update;
` + itemRevUpdateTriggerSQL(stampedRowIDsSQL, itemRevUpdateColumns) + `

DROP TRIGGER trg_items_shown_update;
` + itemShownUpdateTriggerSQL + `
`

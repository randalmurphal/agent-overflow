package store

import "database/sql"

// Migration v194 admits the 'session' item kind: the system row a session
// switch writes in a closed session's boundary turn, which marks where one
// provider session ended and the next began (StartNextSession). A value
// added to the list holds for every stored row, so the items kind CHECK
// is widened in place (rewriteTableDDL) and the table is not rebuilt.
const sessionItemKindMigrationVersion = 194

// ItemKindSession is the kind of a session boundary row.
const ItemKindSession = "session"

// itemsKindCheckOpen opens the items kind CHECK in the table's DDL.
const itemsKindCheckOpen = "CHECK(kind IN ("

// itemsKindsBeforeV194 is the kind set the items CHECK admits before v194.
var itemsKindsBeforeV194 = []string{"'user_text'", "'assistant_text'", "'thinking'", "'compaction_reasoning'",
	"'workflow_proposal'", "'command_result'", "'tool_call'", "'tool_completion'", "'error'", "'compaction'",
	"'terminal_interaction'", "'notification'", "'api_retry'", "'api_error'"}

func widenItemsKindCheck(tx *sql.Tx) error {
	return rewriteTableDDL(tx, func(_, ddl string) (string, error) { return widenItemsKindCheckDDL(ddl) }, "items")
}

// widenItemsKindCheckDDL returns the items DDL with 'session' appended to
// its kind CHECK list.
func widenItemsKindCheckDDL(ddl string) (string, error) {
	return widenCheckListDDL(ddl, itemsKindCheckOpen, itemsKindsBeforeV194, "'"+ItemKindSession+"'", ",\n        ")
}

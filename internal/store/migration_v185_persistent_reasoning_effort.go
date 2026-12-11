package store

import "database/sql"

// Migration v185 admits Codex's 'persistent' reasoning effort in the
// reasoning_effort CHECK of threads and chat_model_profiles. A value added
// to the list holds for every stored row, so both CHECKs are widened in
// place (rewriteTableDDL) and neither table is rebuilt. Which provider may
// use it stays in Go (legalEffortForProvider).
const persistentEffortMigrationVersion = 185

// reasoningEffortCheckOpen opens the reasoning_effort CHECK in the DDL of
// threads and chat_model_profiles.
const reasoningEffortCheckOpen = "CHECK(reasoning_effort IN ("

// reasoningEffortsBeforeV185 is the effort set both CHECKs admit before
// v185 (v163).
var reasoningEffortsBeforeV185 = []string{"'none'", "'minimal'", "'low'", "'medium'", "'high'", "'xhigh'", "'max'", "'ultra'"}

func widenReasoningEffortChecks(tx *sql.Tx) error {
	return rewriteTableDDL(tx, func(_, ddl string) (string, error) { return widenReasoningEffortCheckDDL(ddl) },
		"threads", "chat_model_profiles")
}

// widenReasoningEffortCheckDDL returns a table's DDL with 'persistent'
// appended to its reasoning_effort CHECK list.
func widenReasoningEffortCheckDDL(ddl string) (string, error) {
	return widenCheckListDDL(ddl, reasoningEffortCheckOpen, reasoningEffortsBeforeV185, "'persistent'", ",")
}

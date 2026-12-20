package store

import "testing"

func TestRemoteRetentionMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, 197)
	mustExec(t, db, `INSERT INTO workflow_remote_dispatches (dispatch_id,item_id,phase_id,attempt,computer_id,state,collect_owed,created_at,updated_at)
 VALUES ('d','i','p',1,'b','settled',1,1,1)`)
	mustExec(t, db, `INSERT INTO workflow_remote_receipts (caller_device_id,dispatch_id,request_digest,project_id,input_commit,state,branch,created_at,updated_at)
 VALUES ('a','d','digest','p','input','finished','branch',1,1)`)
	if err := applyMigration(db, migrationByVersion(t, 198)); err != nil {
		t.Fatal(err)
	}
	if countRowsDB(t, db, `SELECT count(*) FROM workflow_remote_dispatches d JOIN workflow_remote_receipts r USING(dispatch_id)
 WHERE d.collect_owed=1 AND r.branch='branch' AND r.retained_changes=0 AND d.retained_changes=0 AND d.retained_branch=''`) != 1 {
		t.Fatal("migration changed an outstanding collect")
	}
}

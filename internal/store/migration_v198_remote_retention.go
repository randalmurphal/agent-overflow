package store

// The destination can repeat its collect answer after a lost reply. The
// initiator keeps that answer with the attempt even after the run ends.
const remoteRetentionV198SQL = `
ALTER TABLE workflow_remote_receipts ADD COLUMN retained_changes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workflow_remote_dispatches ADD COLUMN retained_changes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workflow_remote_dispatches ADD COLUMN retained_branch TEXT NOT NULL DEFAULT '';
`

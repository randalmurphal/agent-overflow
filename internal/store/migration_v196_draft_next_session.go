package store

// Migration v196 lets a draft carry the next session its send starts.
//
// thread_drafts.next_session is the person's staged choice, the JSON the app
// encodes ({kind, provider, model}), or NULL when nothing is staged. Its one
// writer is SetThreadDraftNextSession: the whole-row draft writers leave it
// as it is, a consuming delete compares it (DeleteThreadDraft), and the
// switch the send runs clears it in its commit (SessionBoundary.TakeStagedDraft).
// Every existing draft stages nothing.
const draftNextSessionMigrationVersion = 196

const draftNextSessionV196SQL = `
ALTER TABLE thread_drafts ADD COLUMN next_session TEXT CHECK (next_session IS NULL OR json_valid(next_session));
`

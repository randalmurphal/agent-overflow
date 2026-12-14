package store

// Migration v189 adds threads.account_id, the dedicated provider account a
// thread is bound to: empty for the account pool (Main pool), which every
// thread is until one is bound. Only BindThreadAccount writes it. The
// partial index serves "does any thread name this account" and holds no
// entry until a thread is bound. The account is its provider's, so the
// trigger refuses every statement that changes the provider of a bound row:
// a model-settings write, an assistant handoff's settings copy, a returning
// transfer, or any later writer.
const threadAccountMigrationVersion = 189

const threadAccountV189SQL = `
ALTER TABLE threads ADD COLUMN account_id TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_threads_account ON threads(account_id) WHERE account_id <> '';
CREATE TRIGGER trg_threads_account_keeps_provider
BEFORE UPDATE OF provider ON threads
WHEN OLD.account_id <> '' AND NEW.provider IS NOT OLD.provider
BEGIN
    SELECT RAISE(ABORT, 'store: the thread is bound to a dedicated account, so its provider cannot change');
END;
`

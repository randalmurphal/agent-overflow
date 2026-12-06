package store

// Migration v182 adds nullable hardware step-up key columns to devices so a
// native mobile shell can enroll an Android Keystore EC P-256 signing key
// gated by BiometricPrompt.CryptoObject to satisfy per-call step-up checks.
// All four columns are cleared on device revocation so restoring a revoked
// device never revives an earlier step-up key.
const deviceStepUpKeyV182SQL = `
ALTER TABLE devices ADD COLUMN step_up_public_key TEXT;
ALTER TABLE devices ADD COLUMN step_up_key_thumbprint TEXT;
ALTER TABLE devices ADD COLUMN step_up_key_level TEXT CHECK (step_up_key_level IS NULL OR step_up_key_level IN ('strongbox', 'tee'));
ALTER TABLE devices ADD COLUMN step_up_enrolled_at INTEGER;
CREATE UNIQUE INDEX idx_devices_step_up_key_thumbprint ON devices(step_up_key_thumbprint) WHERE step_up_key_thumbprint IS NOT NULL;
`

const deviceStepUpKeyMigrationVersion = 182

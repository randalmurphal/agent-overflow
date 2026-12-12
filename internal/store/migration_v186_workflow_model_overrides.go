package store

// Migration v186 adds work_items.model_overrides: the provider, model and
// effort a run's starter chose for individual agent turns, resolved against
// the catalog of the computer each turn runs on before the run existed. It
// is a JSON object keyed by override target (`def.ModelOverride` values),
// empty for a run that overrides nothing. The definition source reapplies it
// whenever the run re-reads its definition, so a refresh keeps the models
// the run started with.
const workflowModelOverridesV186SQL = `
ALTER TABLE work_items ADD COLUMN model_overrides TEXT NOT NULL DEFAULT '' CHECK(model_overrides = '' OR json_valid(model_overrides));
`

const workflowModelOverridesMigrationVersion = 186

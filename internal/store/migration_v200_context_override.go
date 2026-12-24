package store

// Old rows always contain a numeric window. Only choices different from
// the shipped defaults are distinguishable from an untouched row.
const contextOverrideV200SQL = `
ALTER TABLE threads ADD COLUMN context_override TEXT NOT NULL DEFAULT ''
 CHECK (context_override = '' OR json_valid(context_override));

CREATE TEMP VIEW context_choices_v200 AS
 WITH original AS (
  SELECT id,provider,model,context_window AS w,session_ref<>'' OR pending_fork_session_ref<>'' AS resumed,
         auto_compact_standard_percent AS standard,
         auto_compact_extended_percent AS extended FROM threads
  UNION ALL
  SELECT NULL,provider,model,context_window,0,0,0 FROM chat_model_profiles
 ), choices AS (
  SELECT id, CASE WHEN provider='codex' THEN 'codex/' || model
       ELSE 'claude/' || trim(substr(model,1,instr(model || '[','[')-1)) END AS key,
   CASE
    WHEN provider='codex' AND model='gpt-5.4' AND w=272000 THEN '{"window":"base"}'
    WHEN provider='codex' AND w>=872000 AND
      (resumed OR (id IS NULL AND model IN ('gpt-6.3-astra','gpt-6.2-astra','gpt-6-astra','gpt-6.2-sol','gpt-6.1-sol','gpt-6.1-terra'))) THEN '{"window":"max"}'
    WHEN provider IN ('claude','claude-tui') AND w=200000
      AND model GLOB 'claude-*' AND model NOT GLOB 'claude-haiku-4*' THEN '{"window":"tokens","size":200000}'
    ELSE '{}' END AS win,
   CASE WHEN w>=872000 THEN extended ELSE standard END AS pct
  FROM original WHERE provider IN ('codex','claude','claude-tui') AND model<>''
 )
 SELECT id,key,CASE WHEN pct>0 THEN json_set(win,'$.compact','percent','$.value',pct) ELSE win END AS pref
 FROM choices WHERE pct>0 OR win<>'{}';

INSERT INTO ui_state(scope,key,value,updated_at)
 SELECT 'user:default','contextPreferences',json_group_object(key,json(pref)),unixepoch()*1000
 FROM context_choices_v200 WHERE id IS NULL HAVING count(*)>0;

UPDATE threads SET context_override = old.pref
 FROM context_choices_v200 old WHERE old.id=threads.id;
-- A remembered smaller window was a seed for new threads only.
-- Preserve the larger histories that predate the profile.
UPDATE threads SET context_override = json_patch('{"window":"tokens","size":1000000}',
  coalesce(nullif(context_override,''),'{}'))
 WHERE provider IN ('claude','claude-tui') AND context_window=1000000 AND
 'claude/' || trim(substr(model,1,instr(model || '[','[')-1)) IN (SELECT key FROM context_choices_v200 WHERE id IS NULL);
UPDATE threads SET context_override = json_patch('{"window":"base"}',
  coalesce(nullif(context_override,''),'{}'))
 WHERE provider='codex' AND context_window<872000 AND 'codex/' || model IN
 (SELECT key FROM context_choices_v200 WHERE id IS NULL AND json_extract(pref,'$.window')='max');
DROP VIEW context_choices_v200;
`

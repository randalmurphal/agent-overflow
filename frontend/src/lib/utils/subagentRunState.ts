import { parseJsonObject } from './parseJsonObject';
import {
  META_KEY_SUBAGENT_PARKED_COMMANDS,
  META_KEY_SUBAGENT_PARKED_REPORT_ID,
  META_KEY_SUBAGENT_PARKED_REPORT_PREVIEW,
  META_KEY_SUBAGENT_RUN_STATE,
  SUBAGENT_RUN_STATES,
} from '../generated/storeConstants';

// A Claude background agent's run state (claude-wire.md §E6b), served on
// the rows of a `ListLiveBackgroundTasks` read and never stored or pushed.
// The keys and states are internal/store/background_tray_run_state.go's.
export const SUBAGENT_RUN_STATE_META = {
  state: META_KEY_SUBAGENT_RUN_STATE,
  parkedCommands: META_KEY_SUBAGENT_PARKED_COMMANDS,
  parkedReportId: META_KEY_SUBAGENT_PARKED_REPORT_ID,
  parkedReportPreview: META_KEY_SUBAGENT_PARKED_REPORT_PREVIEW,
} as const;

export { SUBAGENT_RUN_STATES };
export type SubagentRunStateName = (typeof SUBAGENT_RUN_STATES)[number];

export interface SubagentRunState {
  /**
   * `parked`: the agent reported and waits on background commands it
   * started. `ended`: a session death or a wake Claude dropped settled it.
   */
  state: SubagentRunStateName;
  /** Parked: the background commands the agent was waiting on when it parked. */
  waitingOn: number;
  /**
   * Parked: the run's report, by row id for the full row, with the head the
   * parked stop recorded (the preview its card shows). Null when the run
   * wrote no report.
   */
  report: { id: string; preview: string } | null;
}

function isRunStateName(value: unknown): value is SubagentRunStateName {
  return typeof value === 'string' && (SUBAGENT_RUN_STATES as readonly string[]).includes(value);
}

/** Reads a served run state from a live-list row's meta; null when absent. */
export function subagentRunStateFromMeta(meta: string | undefined): SubagentRunState | null {
  if (!meta?.includes(SUBAGENT_RUN_STATE_META.state)) return null;
  const parsed = parseJsonObject(meta);
  const state = parsed?.[SUBAGENT_RUN_STATE_META.state];
  if (!isRunStateName(state)) return null;
  if (state !== 'parked') return { state, waitingOn: 0, report: null };
  const waitingOn = parsed?.[SUBAGENT_RUN_STATE_META.parkedCommands];
  const id = parsed?.[SUBAGENT_RUN_STATE_META.parkedReportId];
  const preview = parsed?.[SUBAGENT_RUN_STATE_META.parkedReportPreview];
  return {
    state,
    waitingOn: typeof waitingOn === 'number' && waitingOn > 0 ? waitingOn : 0,
    report: typeof id === 'string' && id
      ? { id, preview: typeof preview === 'string' ? preview : '' }
      : null,
  };
}

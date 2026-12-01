// The channels the backend narrows per watched entity — generated from
// internal/transport/event_channels.go's `EntityFiltered` column by
// `make eventgen` into `generated/eventContracts.ts`.
//
// `wsClient.handleEventEntry`'s forward-skip heuristic reads a skipped seq
// as dropped events and answers with a full resync (`eventsTransportGap.ts`).
// Withheld frames on narrowed channels still consume sequence numbers, so the
// heuristic is exempted for these channels while a watch filter is armed.
// Explicit `gap:true` markers keep working on these channels unchanged.
import { ENTITY_FILTERED_CHANNELS } from '../generated/eventContracts';

export { ENTITY_FILTERED_CHANNELS };

const entityFilteredSet: ReadonlySet<string> = new Set(ENTITY_FILTERED_CHANNELS);

/** Whether a watch filter narrows this channel's frames server-side. */
export function isEntityFilteredChannel(channel: string): boolean {
  return entityFilteredSet.has(channel);
}

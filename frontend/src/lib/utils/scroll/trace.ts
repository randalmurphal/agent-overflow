import { UI_TRACE_BUILD_GATE, isUiRenderTraceEnabled, recordUiTrace } from '../uiRenderTrace';

// Guard each call with if (trace). Optional calls leave the payload builders
// in the production bundle even when the build flag is off.
// The runtime switch in a trace build decides whether to run that builder.
export const trace = UI_TRACE_BUILD_GATE ? recordScrollTrace : undefined;

function recordScrollTrace(label: string, build: () => Record<string, unknown>): void {
  if (isUiRenderTraceEnabled()) recordUiTrace(label, build());
}

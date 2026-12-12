// Bundled only for the WKWebView smoke. Keep both scrollers in one transaction
// and well away from either edge so clamping cannot hide accumulated drift.
import { createUseStickToBottomController } from '../lib/utils/scroll/index.svelte';
import { documentScrollGrid } from '../lib/utils/scroll/grid';
import { createScrollLedger } from '../lib/utils/scroll/ledger';
import { SpringMotion } from '../lib/utils/scroll/motion';

const grid = documentScrollGrid(document);
const ledger = createScrollLedger({ scrollGrid: () => grid });
const motion = new SpringMotion();
const [reference, surface] = document.querySelectorAll('section');
reference.scrollTop = 1000;
ledger.claimPosition(surface, 1000, 8000);

let frame = 0;
function step() {
  const target = 1070 + 20 * Math.floor(frame / 7);
  motion.step(surface.scrollTop, target, 1, grid, (_, position) => {
    reference.scrollTop = position;
    const result = ledger.writeFrame(surface, position, target, grid);
    if (!result.written) throw new Error('unexpected follow refusal');
    return result.after;
  });
  if (surface.scrollTop !== reference.scrollTop) throw new Error(`DOM mismatch at frame ${frame}`);
  if (++frame < 60) requestAnimationFrame(step);
  else document.title = String(reference.scrollTop);
}
requestAnimationFrame(() => requestAnimationFrame(step));

// The native delegate holds this frame while a gesture starts. The first
// write must compose with travel that hasn't reached JavaScript yet.
window.addEventListener('swipe', () => {
  const start = surface.scrollTop;
  motion.step(start, start + 100, 1, grid, (_, position, target) => {
    window.alert('swipe');
    if (surface.scrollTop !== start) throw new Error('swipe reached JS before the test write');
    const result = ledger.writeFrame(surface, position, target, grid);
    if (!result.written) throw new Error('missing in-flight write');
    document.title = String(result.after);
    return result.after;
  });
});

// Exercise the controller at a real bottom edge. Delay only JS delivery of
// the wheel so the virtualizer can report layout after the native scroll
// and before the matching input, independent of the machine's event order.
window.addEventListener('handoff', () => {
  const content = surface.querySelector('div')!;
  const height = reference.scrollTop + surface.clientHeight;
  content.style.height = `${height}px`;
  const stick = createUseStickToBottomController({ externalContentGeometry: true });
  const wheel = new Promise<number>((resolve) => {
    surface.addEventListener('wheel', (event) => {
      event.stopImmediatePropagation();
      resolve(event.deltaY);
    }, { passive: true, capture: true, once: true });
  });
  stick.attach(surface, content);
  stick.deliverContentGeometry({
    height, width: surface.clientWidth, viewportHeight: surface.clientHeight,
    windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
  });
  stick.skipWarmup();
  surface.addEventListener('scroll', () => {
    const top = surface.scrollTop;
    if (top >= reference.scrollTop || stick.escapedFromLock) return;
    stick.observe('content');
    void wheel.then((deltaY) => requestAnimationFrame(() => {
      const replay = new WheelEvent('wheel', { deltaY, cancelable: true });
      // The AppKit wheel already moved the native layer. Replay only its intent.
      replay.preventDefault();
      surface.dispatchEvent(replay);
      stick.observe('content');
      requestAnimationFrame(() => {
        document.title = stick.escapedFromLock && surface.scrollTop === top
          ? 'escaped'
          : `error follow reclaimed reader position ${top} at ${surface.scrollTop}`;
      });
    }));
  });
  document.title = 'pinned';
});

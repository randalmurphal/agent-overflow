// Compare the real controller with a scroller placed directly at the same
// CSS positions. Only the native presentation layers can expose drift.
import { createUseStickToBottomController } from '../lib/utils/scroll/index.svelte';
import { connectTestList } from '../lib/utils/scroll/testGeometry';
import { createAnimationFrameBatcher } from '../lib/utils/animationFrameBatcher';
import { documentScrollGrid } from '../lib/utils/scroll/grid';
import { createScrollLedger } from '../lib/utils/scroll/ledger';
import { standaloneScrollHost } from '../lib/utils/scroll/list';

// This page exercises animated follow even when the host requests instant
// placement. Leave every other media query (including resolution) native.
const nativeMatchMedia = window.matchMedia.bind(window);
window.matchMedia = query => nativeMatchMedia(query === '(prefers-reduced-motion: reduce)' ? 'not all' : query);

const [reference, surface] = document.querySelectorAll('section');
const content = surface.querySelector('div')!;
let comparing = true;
const stream = createUseStickToBottomController({
  lastLiveContentAt: () => performance.now(),
  onScrollTopWritten(top, kind) {
    if (comparing) reference.scrollTop = top;
    else if (kind === 'follow') document.title = String(top);
  },
});

const publish = connectTestList(stream);

function deliver(bottom: number) {
  const viewportHeight = surface.clientHeight;
  const height = viewportHeight + bottom;
  content.style.height = `${height}px`;
  publish({
    height, width: surface.clientWidth, viewportHeight,
    windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
  });
}

stream.attach(surface, 'virtualizer');
deliver(1000);
stream.skipWarmup();
let frame = 0;
let sawIntermediateStep = false;
function step() {
  const target = 1070 + 20 * Math.floor(frame / 5);
  if (frame % 5 === 0) deliver(target);
  const top = surface.scrollTop;
  if (frame % 5 !== 0 && top > 1000 && top < target) sawIntermediateStep = true;
  if (top !== reference.scrollTop) throw new Error(`DOM mismatch at frame ${frame}`);
  if (++frame < 60) {
    requestAnimationFrame(step);
    return;
  }
  // Keep the production listeners installed across the comparison and
  // gesture. WebKit commits wheel event regions with the rendered page.
  stream.stopFollowing();
  document.title = sawIntermediateStep ? String(reference.scrollTop) : 'error no intermediate spring step';
}
requestAnimationFrame(() => requestAnimationFrame(step));

// The native delegate holds this frame while a gesture starts. The first
// write must compose with travel that hasn't reached JavaScript yet.
window.addEventListener('swipe', () => {
  const start = surface.scrollTop;
  stream.followReplacement();
  comparing = false;
  // Queue the native gesture immediately before the production spring
  // in the same animation frame. Neither callback yields to a JS event.
  createAnimationFrameBatcher('native-swipe', 'before-dom-update').request(() => {
    window.alert('swipe');
    if (surface.scrollTop !== start) throw new Error('swipe reached JS before the test write');
  });
  deliver(1490);
});

// A prepend and a late scrollToIndex correction can both arrive during
// momentum. The DOM sees the correction before it sees the swipe.
const list = standaloneScrollHost(() => surface, 'row');
function correctList(reason: string, write: (top: number) => void) {
  const top = surface.scrollTop;
  window.alert(reason);
  if (surface.scrollTop !== top) throw new Error(`swipe reached JS before ${reason}`);
  write(top);
  if (surface.scrollTop !== top + 48) throw new Error(`missing ${reason} correction`);
  document.title = String(surface.scrollTop);
}
window.addEventListener('prepend', () => {
  if (stream.owner !== 'reading') throw new Error('swipe did not stop follow');
  stream.detach();
  correctList('prepend', top => {
    content.style.height = '9048px';
    list.onCompensation!({ kind: 'head-splice', target: top + 48, delta: 48 }, top);
  });
});
window.addEventListener('index', () => {
  correctList('index', top => list.applyScrollTarget(top + 48));
});

// Exercise the controller at a real bottom edge. Delay only JS delivery of
// the wheel so the virtualizer can report a resize after the native scroll
// and before the matching input, independent of the machine's event order.
window.addEventListener('handoff', () => {
  const height = reference.scrollTop + surface.clientHeight;
  content.style.height = `${height}px`;
  const stick = createUseStickToBottomController();
  const wheel = new Promise<number>((resolve) => {
    surface.addEventListener('wheel', (event) => {
      event.stopImmediatePropagation();
      resolve(event.deltaY);
    }, { passive: true, capture: true, once: true });
  });
  stick.attach(surface, 'virtualizer');
  const publish = connectTestList(stick);
  const resize = () => publish({
    height, width: surface.clientWidth, viewportHeight: surface.clientHeight,
    windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
  });
  resize();
  stick.skipWarmup();
  surface.addEventListener('scroll', () => {
    const top = surface.scrollTop;
    if (top >= reference.scrollTop || stick.owner !== 'following') return;
    // Shrinking the viewport moves the bottom without moving the reader.
    surface.style.height = `${surface.clientHeight - 20}px`;
    resize();
    // A task and a paint can both run between scroll and wheel on macOS.
    // Give a follow retry time to reach the presentation layer.
    void wheel.then((deltaY) => window.setTimeout(() => {
      const replay = new WheelEvent('wheel', { deltaY, cancelable: true });
      // The AppKit wheel already moved the native layer. Replay only its intent.
      replay.preventDefault();
      surface.dispatchEvent(replay);
      stick.observe('content');
      requestAnimationFrame(() => {
        document.title = stick.owner !== 'following' && surface.scrollTop === top
          ? 'escaped'
          : `error follow reclaimed reader position ${top} at ${surface.scrollTop}`;
      });
    }, 32));
  });
  document.title = 'pinned';
});

// Explicit jumps and scrollbar grabs own the position. With established
// layers, compare the DOM landing with the displayed offset at page zoom.
window.addEventListener('zoom-seed', () => {
  document.body.replaceChildren();
  for (let i = 0; i < 3; i++) {
    const el = document.createElement('section');
    el.style.cssText = 'width:60px;height:100px';
    const child = document.createElement('div');
    child.style.height = '1000px';
    el.append(child);
    document.body.append(el);
    el.scrollTop = 100;
    el.style.scrollBehavior = 'smooth';
  }
  document.title = 'seed';
});

window.addEventListener('zoom-move', () => {
  const [jump, thumb, list] = document.querySelectorAll('section');
  const grid = documentScrollGrid(document);
  const end = jump.scrollHeight - jump.clientHeight;
  const target = jump.scrollTop === 100 ? end : 100;
  createScrollLedger(() => grid).claimPosition(jump, target === end ? 'bottom' : target);
  createScrollLedger(() => grid).claimPosition(thumb, target);
  standaloneScrollHost(() => list, 'offset').scrollbar.scrollTo(target);
  for (const el of [jump, thumb, list]) {
    if (el.scrollTop !== target) throw new Error(`Zoomed DOM mismatch: ${el.scrollTop}, expected ${target}`);
  }
  document.title = String(target);
});

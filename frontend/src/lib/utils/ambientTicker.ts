// The ambient slot grid, and the one ambient indicator that still needs a
// JS timer.
//
// Everything else is CSS keyframes on a compositable property,
// phase-locked to wall clock by utils/ambientPhase.ts (app.css:
// `ambient-pulse`, `ambient-led`, `ambient-spin`, `working-sprite-run`).
// Blink promotes those elements and ticks them off the main thread, so
// they cost no style recalc and no paint at all.
//
// The sidebar status glow is the ONE exception, and the reason is a
// PROPERTY, not a place. Its `--ambient-glow-t` drives three things at
// once in app.css — shadow spread 0→2px, shadow alpha 0→0.22, and the
// ::before's opacity 0.7→1.0, which lifts the 1px border with it.
// box-shadow is not compositable, and opacity alone cannot reproduce
// spread GROWTH: the ring would sit at full width and fade in rather
// than expand. So this timer writes that one custom property inline on
// the rows carrying a glow class.
//
// Nothing else may join it on that argument, and `.animate-pulse` is
// the cautionary tale: it was pulled back in here twice on 2026-08-25
// to de-promote its composited layers, first via root custom properties
// (whole-document invalidation, 2fps springs) and then via per-element
// inline opacity, which `probe frames` costed on the live app at ~31ms/s
// — 9 whole-document paint lifecycles per second, about three quarters
// of the idle renderer main thread. Both flips counted layers instead of
// costing them; the promotion is +1 layer per dot with no overlap
// cascade and 0.01MB of texture for thirty of them. The pulse is a CSS
// animation again and the layers are the cheaper side of that trade.
//
// The rule the two flips broke: an inline style write costs one WHOLE
// DOCUMENT lifecycle per tick, no matter how small the element or how
// few of them there are (measured 2026-08-24: 4 dots and 40 dots both
// 58.9ms/5s, against 0.0ms for the CSS form at either count). Only reach
// for this timer when the property genuinely cannot be a compositable
// CSS animation — not to win back a layer, a class, or an Animation
// object. Per 5s, the sprite's old inline write cost 163.0ms of
// main-thread work; as a CSS animation it costs 0.0ms.
//
// A write is what makes a tick expensive, and the timer stops entirely
// when there is nothing to write — see `armWake` below. A thread
// pending user action is the only thing that arms it, so in an ordinary
// session it is suspended.
//
// The CSS animations' waveforms are specified as per-slot tables in
// ambientCss.browser.test.ts, which samples the rendered animations
// against them; this module's suite pins the glow write to glowTAt.
import { prefersReducedMotion, reducedMotionQuery } from './reducedMotion';
import { startAmbientPhase } from './ambientPhase';
import { createLifetime, type Lifetime } from './lifetime';

/** One step slot: the grid every ambient waveform lands its value
 * changes on (pulse 125ms, LEDs/glow 250ms, spin 125ms). The CSS
 * animations step on it, and the timer arms on it, so a glow write
 * catches its 250ms boundaries exactly. */
export const AMBIENT_SLOT_MS = 125;

const mod = (x: number, m: number): number => ((x % m) + m) % m;

/**
 * Status-glow interpolation factor t ∈ [0,1]. Keyframes: rest → peak
 * @50% → rest over 2.5s, steps(5, jump-none) per segment — 5 values per
 * 1.25s half, 250ms per slot. app.css derives box-shadow spread/alpha
 * and opacity from this single factor.
 */
export function glowTAt(tMs: number): number {
  const slot = Math.floor(mod(tMs, 2500) / 250);
  return slot < 5 ? slot / 4 : (9 - slot) / 4;
}

function formatValue(v: number): string {
  return String(Math.round(v * 10000) / 10000);
}

const GLOW_CLASSES = ['status-glow-warning', 'status-glow-info'] as const;
const GLOW_SELECTOR = GLOW_CLASSES.map((name) => `.${name}`).join(',');

function hasGlowClass(el: Element): boolean {
  const list = el.classList;
  return list.contains('status-glow-warning') || list.contains('status-glow-info');
}

function hasActiveGlow(): boolean {
  for (const name of GLOW_CLASSES) {
    if (document.getElementsByClassName(name).length > 0) return true;
  }
  return false;
}

// High-churn subtrees that can never host sidebar/workflow status glows (e.g.
// virtualized message timelines) register here so the suspended wake observer
// splits observation around them: Blink never records or delivers MutationRecords
// for streaming DOM traffic inside excluded roots.
const excludedWakeRoots = new Set<Element>();
let onExcludedRootsChanged: (() => void) | null = null;

export function registerAmbientGlowExcludedRoot(root: Element): () => void {
  excludedWakeRoots.add(root);
  onExcludedRootsChanged?.();
  return () => {
    if (excludedWakeRoots.delete(root)) onExcludedRootsChanged?.();
  };
}

function isInsideExcludedRoot(node: Node): boolean {
  for (const root of excludedWakeRoots) {
    if (root.contains(node)) return true;
  }
  return false;
}

/** Consecutive empty ticks before the timer suspends. One second, so a
 * surface that briefly has no indicator does not thrash the timer off
 * and on. */
const IDLE_TICKS_BEFORE_SUSPEND = 8;

/** Elements carrying the ticker-written `--ambient-glow-t`, for
 * mark-and-sweep clearing when they lose the glow class or leave the
 * document. */
const styled = new Set<Element>();

function clearStyles(el: Element): void {
  (el as HTMLElement | SVGElement).style.removeProperty('--ambient-glow-t');
}

function clearAllStyles(): void {
  for (const el of styled) clearStyles(el);
  styled.clear();
}

/** Returns whether any consumer is currently on screen. */
function writeStyles(tMs: number): boolean {
  const seen = new Set<Element>();
  const glowT = formatValue(glowTAt(tMs));

  for (const name of GLOW_CLASSES) {
    for (const el of document.getElementsByClassName(name)) {
      const style = (el as HTMLElement | SVGElement).style;
      if (style.getPropertyValue('--ambient-glow-t') !== glowT) {
        style.setProperty('--ambient-glow-t', glowT);
      }
      seen.add(el);
      styled.add(el);
    }
  }

  // Sweep: anything styled on a previous tick that no longer carries a
  // glow class (toggled off, or detached) falls back to the CSS rest
  // state, t=0. Clearing a detached element is harmless.
  for (const el of styled) {
    if (!seen.has(el)) {
      clearStyles(el);
      styled.delete(el);
    }
  }
  return seen.size > 0;
}

/** Starts the timer, its wake observer and listeners. Returns the stop
 * that halts them and clears every inline style the ticker wrote. */
function install(): () => void {
  const life = createLifetime();
  let cancelTick: (() => void) | null = null;
  // The suspended timer's wake observer, a child so each suspension's
  // observer is released when the timer resumes.
  let wake: Lifetime | null = null;
  let idleTicks = 0;

  function arm(): void {
    const now = Date.now();
    cancelTick = life.timeout(tick, AMBIENT_SLOT_MS - (now % AMBIENT_SLOT_MS) || AMBIENT_SLOT_MS);
  }

  const DEEP_WAKE_OPTS: MutationObserverInit = {
    childList: true,
    subtree: true,
    attributes: true,
    attributeFilter: ['class'],
  };
  const SHALLOW_WAKE_OPTS: MutationObserverInit = {
    childList: true,
    subtree: false,
    attributes: true,
    attributeFilter: ['class'],
  };

  /**
   * Suspend the timer until the DOM changes. An indicator cannot appear
   * without either being inserted or having its class list rewritten, so
   * those two mutations are the complete wake set — the timer resumes in
   * the same microtask checkpoint as the change that needs it, with no
   * visible delay before the first write.
   *
   * When high-churn excluded roots are registered (e.g. virtualized message
   * timelines), observe each ancestor along the path to those roots shallowly
   * (`subtree: false`) and observe only the non-excluded sibling subtrees with
   * `subtree: true`. Blink then never allocates MutationRecords or schedules
   * microtasks for streaming DOM mutations inside excluded roots.
   */
  function armWake(): void {
    if (typeof MutationObserver !== 'function' || document.body === null) {
      arm();
      return;
    }
    wake?.dispose();
    wake = life.child();
    const body = document.body;

    // Collect top-level connected excluded roots inside document.body and their
    // ancestor chains so we can split observation around them.
    const activeExcluded = new Set<Element>();
    for (const root of excludedWakeRoots) {
      if (root === body || !root.isConnected || !body.contains(root)) continue;
      let nested = false;
      for (const other of excludedWakeRoots) {
        if (other !== root && other !== body && other.isConnected && other.contains(root)) {
          nested = true;
          break;
        }
      }
      if (!nested) activeExcluded.add(root);
    }
    const ancestorPath = new Set<Element>();
    for (const root of activeExcluded) {
      let cur: Element | null = root.parentElement;
      while (cur !== null && cur !== body.parentElement) {
        ancestorPath.add(cur);
        if (cur === body) break;
        cur = cur.parentElement;
      }
    }

    const observer = wake.observe(
      new MutationObserver((records) => {
        for (const record of records) {
          const target = record.target;
          if (excludedWakeRoots.size > 0 && isInsideExcludedRoot(target)) continue;
          if (record.type === 'attributes') {
            if (target instanceof Element && target.isConnected && hasGlowClass(target)) {
              syncNow();
              return;
            }
          } else {
            const targetOnSplitPath = target instanceof Element && ancestorPath.has(target);
            for (const node of record.addedNodes) {
              if (!(node instanceof Element) || !node.isConnected) continue;
              if (activeExcluded.has(node)) continue;
              if (
                hasGlowClass(node)
                || (node.childElementCount > 0 && node.querySelector(GLOW_SELECTOR) !== null)
              ) {
                syncNow();
                return;
              }
              // A newly inserted sibling along the shallow-observed ancestor path
              // (e.g. a modal, workflow pane, or test fixture) must also be
              // watched deeply so a later class toggle inside it wakes the timer.
              if (targetOnSplitPath && !ancestorPath.has(node) && !isInsideExcludedRoot(node)) {
                observer.observe(node, DEEP_WAKE_OPTS);
              }
            }
          }
        }
      }),
      body,
      activeExcluded.size === 0 ? DEEP_WAKE_OPTS : SHALLOW_WAKE_OPTS,
    );

    if (activeExcluded.size === 0) return;

    for (const ancestor of ancestorPath) {
      if (ancestor !== body) observer.observe(ancestor, SHALLOW_WAKE_OPTS);
      for (const child of ancestor.children) {
        if (ancestorPath.has(child) || activeExcluded.has(child)) continue;
        observer.observe(child, DEEP_WAKE_OPTS);
      }
    }
  }

  function tick(): void {
    cancelTick = null;
    if (prefersReducedMotion()) {
      // Static indicators. The reduced-motion change listener is the wake
      // signal, so no timer and no observer while the preference holds.
      clearAllStyles();
      return;
    }
    if (document.hidden) {
      // Nothing renders. Leave stale values and stop entirely; the
      // visibilitychange listener re-syncs the instant the page is back.
      return;
    }
    idleTicks = writeStyles(Date.now()) ? 0 : idleTicks + 1;
    if (idleTicks >= IDLE_TICKS_BEFORE_SUSPEND) armWake();
    else arm();
  }

  function syncNow(): void {
    cancelTick?.();
    cancelTick = null;
    wake?.dispose();
    wake = null;
    idleTicks = 0;
    tick();
  }

  onExcludedRootsChanged = () => {
    if (wake === null) return;
    // Disposing the prior wake observer drops undelivered MutationRecords from
    // the current flush; scan live glow classes before re-arming so a glow
    // added in the same flush as a timeline mount/unmount never drops its wake.
    if (hasActiveGlow()) {
      syncNow();
      return;
    }
    armWake();
  };
  life.add(() => {
    onExcludedRootsChanged = null;
  });
  life.add(clearAllStyles);
  life.add(startAmbientPhase());
  life.listen(reducedMotionQuery(), 'change', syncNow);
  life.listen(document, 'visibilitychange', syncNow);
  tick();
  return life.dispose;
}

let refs = 0;
let uninstall: (() => void) | null = null;

/**
 * Start the ambient indicator machinery (refcounted — concurrent starts
 * share one timer and one phase listener). Returns an idempotent stop;
 * the last stop halts the timer, removes every listener and clears every
 * inline style it wrote, so a stopped ticker leaves no residue.
 */
export function startAmbientTicker(): () => void {
  refs += 1;
  if (refs === 1) uninstall = install();
  let stopped = false;
  return () => {
    if (stopped) return;
    stopped = true;
    refs -= 1;
    if (refs === 0) {
      uninstall?.();
      uninstall = null;
    }
  };
}

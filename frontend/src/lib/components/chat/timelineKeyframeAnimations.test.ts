// The transition and Svelte directive checks do not cover keyframes.
// Keep continuously running indicators stepped to limit idle work. In
// chat rows, restrict animations to opacity so they cannot move content
// during a scroll correction. See docs/architecture/timeline-rendering.md#motion-inside-a-row.
// Check CSS utilities and inline animation declarations. Exceptions are
// specific to the file and animation and must still be in use.
// The component scan covers chat. Also inspect imported controls such
// as the shared button's spinner and rendered Markdown when changing them.

import { describe, expect, it } from 'vitest';
import appCss from '../../../app.css?raw';

// Read through an import so that `vitest --changed` selects this file when a
// chat component changes.
const CHAT_COMPONENTS = import.meta.glob<string>('./**/*.svelte', { query: '?raw', import: 'default', eager: true });

/** Tailwind ships these `animate-*` utilities without an app.css
 * declaration. Each is armed unless @theme redefines or disarms it, and
 * its keyframes are Tailwind's, so this file cannot read what they
 * animate — they resolve as UNKNOWN and fail closed into the allowlist. */
const TAILWIND_ANIMATE_UTILITIES = ['spin', 'ping', 'bounce', 'pulse'];

/** Properties an animation inside the scroller may touch: they move light,
 * never geometry. */
const PAINT_ONLY = new Set(['opacity']);

const OUTSIDE_SCROLLER_ALLOWLIST: Record<string, Record<string, string>> = {
  'MessageTimeline.svelte': {
    'animation: nav-jump-flash-fade':
      "the explicit-jump landing flash is an overlay on the NON-SCROLLING wrapper, a sibling after the scroller in source order, placed there deliberately so no row gains an animation; its keyframes are local to the component (opacity only, one shot, fill-mode forwards) and a jump is an instant teleport, not a compensated move",
  },
};

function readCss(): string {
  return appCss;
}

/** Every `@keyframes` block in app.css, mapped to the properties it
 * animates. Brace-balanced rather than regex-matched: each keyframe
 * selector inside the block opens a nested body. */
function keyframeProperties(css: string): Map<string, Set<string>> {
  const byName = new Map<string, Set<string>>();
  const opener = /@keyframes\s+([A-Za-z0-9_-]+)\s*\{/g;

  for (let match = opener.exec(css); match !== null; match = opener.exec(css)) {
    let depth = 1;
    let end = opener.lastIndex;
    while (end < css.length && depth > 0) {
      if (css[end] === '{') depth += 1;
      else if (css[end] === '}') depth -= 1;
      end += 1;
    }
    const properties = new Set<string>();
    for (const chunk of css.slice(opener.lastIndex, end - 1).split(/[;{}]/)) {
      const declaration = /^\s*([a-z-]+)\s*:/.exec(chunk);
      if (declaration) properties.add(declaration[1]!);
    }
    byName.set(match[1]!, properties);
  }

  if (byName.size === 0) throw new Error('no @keyframes parsed from app.css; the rules would pass vacuously');
  return byName;
}

/**
 * Class names app.css or Tailwind arms with a running keyframe
 * animation, mapped to the shorthand that arms them. `null` means armed
 * but declared somewhere this file cannot read (a Tailwind builtin).
 */
function armedClasses(css: string): Map<string, string | null> {
  const armed = new Map<string, string | null>();

  // Tailwind utilities, minus any the @theme block disarms.
  const disarmed = new Set<string>();
  for (const [, name, value] of css.matchAll(/--animate-([a-z0-9-]+)\s*:\s*([^;]+);/g)) {
    if (value.trim().startsWith('none')) disarmed.add(`animate-${name}`);
    else armed.set(`animate-${name}`, value.trim());
  }
  for (const name of TAILWIND_ANIMATE_UTILITIES) {
    const cls = `animate-${name}`;
    if (!disarmed.has(cls) && !armed.has(cls)) armed.set(cls, null);
  }

  // Authored rules that run an animation, e.g. `.stepped-spin { animation: … }`.
  for (const [, selector, body] of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const declaration = /(?<![-\w])animation(?:-name)?\s*:\s*([^;]+)/.exec(body);
    if (!declaration || declaration[1]!.trim().startsWith('none')) continue;
    for (const [, cls] of selector.matchAll(/\.([a-zA-Z0-9_-]+)/g)) armed.set(cls, declaration[1]!.trim());
  }

  if (armed.size === 0) throw new Error('no armed animation classes parsed; the rules would pass vacuously');
  return armed;
}

const STEPPED = /steps\s*\(|step-start|step-end/;

/** Properties a shorthand's keyframes animate, or `null` when the
 * keyframes are not in app.css and this file cannot tell. */
function animatedProperties(
  declaration: string | null,
  keyframes: Map<string, Set<string>>,
): Set<string> | null {
  if (declaration === null) return null;
  const properties = new Set<string>();
  let matched = false;
  for (const [name, props] of keyframes) {
    if (!new RegExp(`(?<![\\w-])${name}(?![\\w-])`).test(declaration)) continue;
    matched = true;
    for (const property of props) properties.add(property);
  }
  return matched ? properties : null;
}

/** Every chat component's animation hits: the label the allowlist keys
 * on, and the shorthand behind it. */
function animationUsers(): Map<string, Map<string, string | null>> {
  const armed = armedClasses(readCss());
  const users = new Map<string, Map<string, string | null>>();
  let scanned = 0;

  for (const [file, source] of Object.entries(CHAT_COMPONENTS)) {
    scanned += 1;
    // HTML comments can quote a class while documenting why it is absent.
    const text = source.replace(/<!--[\s\S]*?-->/g, '');
    const hits = new Map<string, string | null>();

    for (const [cls, declaration] of armed) {
      if (new RegExp(`(?<![\\w-])${cls}(?![\\w-])`).test(text)) hits.set(cls, declaration);
    }
    // An `animation:` shorthand written straight into the component
    // reaches the same place without going through a class at all.
    for (const [, value] of text.matchAll(/(?<![-\w])animation(?:-name)?\s*:\s*([^;'"`\n]+)/g)) {
      const declaration = value.trim();
      if (!declaration.startsWith('none')) hits.set(`animation: ${declaration}`, declaration);
    }

    if (hits.size > 0) users.set(file.slice('./'.length), hits);
  }

  if (scanned === 0) throw new Error('no .svelte files found; the rule would pass vacuously');
  return users;
}

describe('standing animations are stepped', () => {
  it('app.css arms no smoothly interpolated infinite animation', () => {
    const css = readCss();
    const declarations: [string, string][] = [];
    for (const [, name, value] of css.matchAll(/--animate-([a-z0-9-]+)\s*:\s*([^;]+);/g)) {
      declarations.push([`--animate-${name}`, value.trim()]);
    }
    for (const [, selector, body] of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
      const declaration = /(?<![-\w])animation(?:-name)?\s*:\s*([^;]+)/.exec(body);
      if (declaration) declarations.push([selector.trim(), declaration[1]!.trim()]);
    }

    expect(declarations.length, 'no animation declarations parsed; the rule would pass vacuously').toBeGreaterThan(0);

    const smooth = declarations
      .filter(([, value]) => /(?<![-\w])infinite(?![-\w])/.test(value) && !STEPPED.test(value))
      .map(([where, value]) => `${where}: ${value}`);

    expect(
      smooth,
      'An infinite animation with a smooth timing function presents a GPU frame every vsync for as ' +
        'long as it is on screen — a standing 165/s client on a 165Hz panel, which stutters other ' +
        'applications (2026-07-04). Give it a steps()/step-end timing function on the ambient 125ms ' +
        'slot grid; the ambient indicators all read as the same motion stepped.',
    ).toEqual([]);
  });
});

describe('timeline keyframe animations', () => {
  it('no chat component animates anything but opacity', () => {
    const keyframes = keyframeProperties(readCss());
    const offenders: string[] = [];

    for (const [file, hits] of animationUsers()) {
      const allowed = OUTSIDE_SCROLLER_ALLOWLIST[file] ?? {};
      for (const [hit, declaration] of hits) {
        if (hit in allowed) continue;
        const properties = animatedProperties(declaration, keyframes);
        if (properties === null) {
          offenders.push(`${file}: ${hit} (keyframes not in app.css — cannot tell what it animates)`);
          continue;
        }
        const moving = [...properties].filter((property) => !PAINT_ONLY.has(property));
        if (moving.length > 0) offenders.push(`${file}: ${hit} animates ${moving.join(', ')}`);
      }
    }

    expect(
      offenders,
      'Animate only opacity in timeline rows. For an animation outside the scroller, ' +
        'record where it mounts and what it animates in the allowlist. ' +
        'See docs/architecture/timeline-rendering.md#motion-inside-a-row.',
    ).toEqual([]);
  });

  it('the allowlist stays shrink-only', () => {
    const users = animationUsers();
    const stale: string[] = [];
    for (const [file, allowed] of Object.entries(OUTSIDE_SCROLLER_ALLOWLIST)) {
      const hits = users.get(file);
      for (const hit of Object.keys(allowed)) {
        if (hits === undefined || !hits.has(hit)) stale.push(`${file}: ${hit}`);
      }
    }

    expect(
      stale,
      'allowlist entries whose animation is gone must be removed, or the list stops describing the tree ' +
        'and starts pre-approving',
    ).toEqual([]);
  });
});

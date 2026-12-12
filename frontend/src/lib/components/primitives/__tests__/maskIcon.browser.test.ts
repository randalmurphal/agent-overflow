import { describe, it, expect, afterEach } from 'vitest';
// Import the REAL production stylesheet: the mask-icon contract is split
// between the generated mask-sprite stylesheet (`.ao-lucide-N`/`.ao-mi-N`
// shape classes), inline rem size on the span, and app.css
// (`.lucide-icon`/`.mask-icon`: display, background-color: currentColor,
// mask-size/position/repeat, and the `forced-colors: active` -> CanvasText
// fallback). These assertions are cascade-coupled on purpose: delete the
// app.css rule and every icon in the app renders as an empty box, which
// happy-dom cannot see.
import '../../../../app.css';
import { mount, unmount } from 'svelte';
import Search from '@lucide/svelte/icons/search';
import Icon from '../Icon.svelte';
import SteppedSpinner from '../SteppedSpinner.svelte';
import AntigravityIcon from '../brand/AntigravityIcon.svelte';
import ClaudeIcon from '../brand/ClaudeIcon.svelte';
import OpenAIIcon from '../brand/OpenAIIcon.svelte';
import ToolKindIcon from '../../chat/ToolKindIcon.svelte';
import StatusMark from '../../issues/StatusMark.svelte';
import ProviderIcon from '../../shared/ProviderIcon.svelte';

const roots: Array<{ host: HTMLElement; instance: Record<string, unknown> }> = [];

function mountIn(component: unknown, props: Record<string, unknown>): HTMLElement {
  const host = document.createElement('div');
  // A known inherited color so currentColor resolution is assertable.
  host.style.color = 'rgb(10, 200, 30)';
  document.body.appendChild(host);
  const instance = mount(component as never, { target: host, props }) as Record<string, unknown>;
  roots.push({ host, instance });
  return host;
}

afterEach(() => {
  for (const { host, instance } of roots.splice(0)) {
    void unmount(instance as never);
    host.remove();
  }
});

describe('mask icons (cascade-coupled)', () => {
  it('a lucide icon renders as a sprite-masked span with currentColor paint and the exact box', () => {
    const host = mountIn(Icon, { icon: Search, size: 12 });
    const span = host.querySelector('span.lucide-icon') as HTMLElement;
    expect(span).not.toBeNull();
    expect(host.querySelector('svg')).toBeNull();
    const cs = getComputedStyle(span);
    expect(cs.display).toBe('inline-block');
    // Same-document sprite reference, never a data-URI image: each distinct
    // image URI costs an isolated SVG document (page + LocalDOMWindow +
    // singleton roster) in Blink, and those documents' tiny long-lived
    // singletons pinned near-empty Oilpan pages (renderer floor ratchet,
    // 2026-08-25).
    expect(span.getAttribute('style') ?? '').not.toMatch(/mask-image/i);
    expect(cs.maskImage).toContain('#ao-lucide-');
    expect(cs.maskImage).not.toContain('data:');
    expect(cs.backgroundColor).toBe('rgb(10, 200, 30)');
    const rect = span.getBoundingClientRect();
    expect(rect.width).toBe(12);
    expect(rect.height).toBe(12);
    // The referenced mask exists in the patch's hidden sprite root.
    const id = /#(ao-lucide-\d+)/.exec(cs.maskImage)![1];
    const mask = document.getElementById(id)!;
    expect(mask.closest('svg[data-mask-sprite="lucide"]')).not.toBeNull();
    expect(getComputedStyle(mask).maskType).toBe('alpha');
  });

  it('icon boxes are rem, so a 200% Interface scale (32px root) doubles them', () => {
    const root = document.documentElement;
    root.style.setProperty('font-size', '32px');
    try {
      const wrapped = mountIn(Icon, { icon: Search, size: 12 }).querySelector('span.lucide-icon')!;
      // A direct render goes through the @lucide/svelte patch, not iconBoxStyle.
      const direct = mountIn(Search, { size: 12 }).querySelector('span.lucide-icon')!;
      for (const span of [wrapped, direct]) {
        const rect = span.getBoundingClientRect();
        expect([rect.width, rect.height]).toEqual([24, 24]);
      }
    } finally {
      root.style.removeProperty('font-size');
    }
    const direct = mountIn(Search, { size: 12 }).querySelector('span.lucide-icon')!;
    expect(direct.getBoundingClientRect().width).toBe(12);
  });

  it('every icon primitive doubles with the 32px root, beside Icon and ToolKindIcon', () => {
    // [component, props, box at the default root]
    const cases: Array<[string, unknown, Record<string, unknown>, number]> = [
      ['Icon', Icon, { icon: Search, size: 12 }, 12],
      ['ToolKindIcon', ToolKindIcon, { kind: 'terminal' }, 14],
      ['ProviderIcon claude', ProviderIcon, { provider: 'claude', size: 13 }, 13],
      ['ProviderIcon codex', ProviderIcon, { provider: 'codex', size: 13 }, 13],
      ['ProviderIcon agy', ProviderIcon, { provider: 'agy', size: 13 }, 13],
      ['ProviderIcon unknown', ProviderIcon, { provider: 'zzz', size: 13 }, 13],
      ['ClaudeIcon', ClaudeIcon, { size: 16 }, 16],
      ['OpenAIIcon', OpenAIIcon, { size: 16 }, 16],
      ['AntigravityIcon', AntigravityIcon, { size: 16 }, 16],
      ['SteppedSpinner', SteppedSpinner, { size: 11, animate: false }, 11],
      ['StatusMark', StatusMark, { group: 'done', size: 13 }, 13],
    ];
    const boxes = (): Array<[string, number, number]> => cases.map(([label, component, props]) => {
      const el = mountIn(component, props).firstElementChild!;
      const rect = el.getBoundingClientRect();
      return [label, rect.width, rect.height];
    });
    expect(boxes()).toEqual(cases.map(([label, , , px]) => [label, px, px]));
    const root = document.documentElement;
    root.style.setProperty('font-size', '32px');
    try {
      expect(boxes()).toEqual(cases.map(([label, , , px]) => [label, px * 2, px * 2]));
    } finally {
      root.style.removeProperty('font-size');
    }
  });

  it('a ToolKindIcon renders as a sprite-masked span through the same rule', () => {
    const host = mountIn(ToolKindIcon, { kind: 'terminal' });
    const span = host.querySelector('span.mask-icon') as HTMLElement;
    expect(span).not.toBeNull();
    const cs = getComputedStyle(span);
    expect(span.getAttribute('style') ?? '').not.toMatch(/mask-image/i);
    expect(cs.maskImage).toContain('#ao-mi-');
    expect(cs.maskImage).not.toContain('data:');
    expect(cs.display).toBe('inline-block');
    const id = /#(ao-mi-\d+)/.exec(cs.maskImage)![1];
    expect(document.getElementById(id)!.closest('svg[data-mask-sprite]')).not.toBeNull();
  });

  it('app.css carries the forced-colors CanvasText fallback for both classes', () => {
    // Windows High Contrast strips background-color; without this media
    // block every mask icon disappears. Cannot be emulated per-test in
    // vitest-browser, so pin the rule's existence in the loaded cascade.
    let found = false;
    for (const sheet of Array.from(document.styleSheets)) {
      let rules: CSSRuleList;
      try {
        rules = sheet.cssRules;
      } catch {
        continue;
      }
      for (const rule of Array.from(rules)) {
        if (
          rule instanceof CSSMediaRule &&
          rule.conditionText.includes('forced-colors') &&
          Array.from(rule.cssRules).some(
            (r) =>
              r instanceof CSSStyleRule &&
              r.selectorText.includes('.lucide-icon') &&
              r.selectorText.includes('.mask-icon') &&
              r.style.backgroundColor.toLowerCase() === 'canvastext',
          )
        ) {
          found = true;
        }
      }
    }
    expect(found).toBe(true);
  });
});

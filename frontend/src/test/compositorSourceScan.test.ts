import { describe, expect, it } from 'vitest';
import {
  findCompositorSourceFindings,
  findDirectAnimateCalls,
  findInlineCustomPropertyFindings,
  findInlineMaskImageFindings,
  findStyleDirectiveFindings,
  GPU_SURFACE_KINDS,
} from './compositorSourceScan';

function kinds(source: string): string[] {
  return findCompositorSourceFindings(source).map((finding) => finding.kind);
}

describe('compositor source scan', () => {
  it.each([
    ['Tailwind will-change', '<div class="will-change-transform">', 'will-change utility'],
    ['CSS will-change', '.row { will-change: transform; }', 'will-change declaration'],
    ['DOM willChange', "row.style.willChange = 'transform';", 'willChange property assignment'],
    ['style object willChange', "Object.assign(row.style, { position: 'fixed', willChange: 'transform' });", 'willChange object property'],
    ['DOM transform', "row.style.transform = 'translateY(1px)';", 'DOM transform property assignment'],
    ['transform setProperty', "row.style.setProperty('transform', value);", 'transform setProperty'],
    ['will-change setProperty', "row.style.setProperty('will-change', value);", 'will-change setProperty'],
    ['Svelte style directive', '<div style:translate={offset}>', 'Svelte transform style directive'],
    ['CSS transform', '.row { transform: translateY(1px); }', 'transform declaration or keyframe'],
    ['Tailwind transform', '<div class="translate-y-px">', 'Tailwind transform utility'],
    ['Web Animations keyframe', "el.animate([{ transform: 'translateY(1px)' }]);", 'transform declaration or keyframe'],
    ['Tailwind backdrop blur', '<div class="bg-overlay backdrop-blur-md">', 'backdrop filter'],
    ['Tailwind arbitrary backdrop blur', '<div class="backdrop-blur-[2px]">', 'backdrop filter'],
    ['CSS backdrop-filter', '.scrim { -webkit-backdrop-filter: blur(4px); }', 'backdrop filter'],
    ['DOM backdropFilter', "el.style.backdropFilter = 'blur(4px)';", 'backdrop filter'],
    ['arbitrary translateZ', '<div class="[transform:translateZ(0)]">', '3D transform function'],
    ['translate3d value', 'copy.style.transform = `translate3d(${x}px, 0, 0)`;', '3D transform function'],
    ['CSS mask-image', '.fade { mask-image: linear-gradient(black, transparent); }', 'mask image'],
    ['prefixed mask-image', '.fade { -webkit-mask-image: url(#m); }', 'mask image'],
    ['inline mask-image', '<span style="mask-image:{ref}"></span>', 'mask image'],
    ['mask shorthand with an image', '.fade { mask: linear-gradient(black, transparent); }', 'mask image'],
    ['mask setProperty', "icon.style.setProperty('mask-image', ref);", 'mask image'],
    ['DOM maskImage', 'icon.style.maskImage = ref;', 'mask image'],
    ['animation-timeline', '.pan { animation-timeline: scroll(self x); }', 'scroll-driven animation'],
    ['view-timeline-name', '.row { view-timeline-name: --row; }', 'scroll-driven animation'],
    ['DOM animationTimeline', 'el.style.animationTimeline = timeline;', 'scroll-driven animation'],
    ['JS ScrollTimeline', 'const timeline = new ScrollTimeline({ source: el, axis: "x" });', 'scroll-driven animation'],
    ['JS ViewTimeline', 'el.animate(frames, { timeline: new ViewTimeline({ subject: el }) });', 'scroll-driven animation'],
    ['CSS filter function', '.glyph { filter: drop-shadow(0 0 1px black); }', 'filter'],
    ['Tailwind blur', '<img class="blur-sm">', 'filter'],
    ['Tailwind drop-shadow', '<svg class="drop-shadow">', 'filter'],
    ['CSS sticky', '.bar { position: sticky; top: 0; }', 'sticky position'],
    ['Tailwind sticky', '<footer class="sticky bottom-0">', 'sticky position'],
    ['Svelte class directive sticky', '<div class:sticky={pinned}>', 'sticky position'],
  ])('finds %s', (_label, source, expectedKind) => {
    expect(kinds(source)).toContain(expectedKind);
  });

  it('ignores comments and assignments that only clear inherited state', () => {
    const source = `
      // row.style.transform = 'translateY(1px)';
      /* .row { will-change: transform; } */
      <!-- <div class="will-change-transform translate-y-px"> -->
      row.style.transform = 'none';
      row.style.willChange = '';
      Object.assign(row.style, { willChange: '' });
      row.style.setProperty('translate', '');
    `;
    expect(findCompositorSourceFindings(source)).toEqual([]);
  });

  it('ignores GPU surface lookalikes that are not CSS', () => {
    const source = `
      function pick(filter: CardFilter, mask: number) { return { filter: matches(filter), mask: mask | 1 }; }
      const sticky = (source: string): RegExp => new RegExp(source, 'y');
      const ISSUE_AT = sticky(ISSUE_SOURCE);
      input.addEventListener('blur', onBlur);
      <input onblur={close} on:blur={close}>
      .scrim { filter: none; backdrop: none; }
    `;
    expect(findCompositorSourceFindings(source)).toEqual([]);
  });

  it('ignores GPU surface triggers inside comments', () => {
    const source = `
      // <div class="backdrop-blur-md sticky [transform:translateZ(0)]">
      /* .fade { mask-image: url(#m); animation-timeline: scroll(); filter: blur(2px); } */
      <!-- <div class="blur-sm drop-shadow"> -->
    `;
    expect(findCompositorSourceFindings(source)).toEqual([]);
  });

  it('blanks a comment after a regex literal holding a quote or backtick', () => {
    const source = [
      'const SIGIL = /[A-Za-z0-9_/@.&`-]/;',
      "const QUOTE = /['\"]/g, ratio = a / b;",
      '// the sticky scan stays sticky with backdrop-blur-md',
      '<div class="sticky">',
    ].join('\n');
    expect(findCompositorSourceFindings(source)).toEqual([
      { kind: 'sticky position', line: 4, source: '<div class="sticky">' },
    ]);
  });

  it('reads the slash of a closing tag as markup, not a regex', () => {
    // Read as a regex, `/span><style>/` would swallow the comment's opener
    // and leave its text scanned.
    const source = '<span>a</span><style>/* .x { backdrop-filter: blur(2px); } */</style>';
    expect(findCompositorSourceFindings(source)).toEqual([]);
  });

  it('names every GPU surface kind it can report', () => {
    const reported = new Set(findCompositorSourceFindings([
      '<div class="backdrop-blur-sm [transform:translateZ(0)] blur-sm sticky">',
      '.a { mask-image: url(#m); animation-timeline: scroll(); }',
    ].join('\n')).map((finding) => finding.kind));
    expect([...GPU_SURFACE_KINDS].sort()).toEqual([...reported].filter((kind) => GPU_SURFACE_KINDS.has(kind)).sort());
  });

  it('ignores a comment after a template literal with substitutions', () => {
    const source = `
      const label = \`\${count} of \${total.at(\`\${index}\`)}\`;
      const other = { key: \`a\${b}\` };
      // a standing indicator must not use animate-spin
    `;
    expect(findCompositorSourceFindings(source)).toEqual([]);
    expect(kinds(`const label = \`\${count}\`;\n<div class="animate-spin">`)).toEqual(['continuous spin animation']);
  });
});

describe('inline mask-image source scan', () => {
  it.each([
    ['inline style attribute', '<span style="width:12px;-webkit-mask-image:url(#ao-mi-1);mask-image:url(#ao-mi-1)"></span>'],
    ['dynamic inline style attribute', '<span style="mask-image:{ref}"></span>'],
    ['Svelte style directive', '<span style:mask-image={ref}></span>'],
    ['prefixed Svelte style directive', '<span style:-webkit-mask-image={ref}></span>'],
    ['DOM setProperty', "icon.style.setProperty('mask-image', ref);"],
    ['DOM prefixed setProperty', "icon.style.setProperty('-webkit-mask-image', ref);"],
    ['DOM style property assignment', 'icon.style.maskImage = ref;'],
    ['HTML attribute builder', "attribute('style', `width:13px;mask-image:${ref}`)"],
    ['inline style string builder', 'return `width:${size}px;mask-image:${maskRef}`;'],
  ])('flags %s', (_label, source) => {
    expect(findInlineMaskImageFindings(source).length).toBeGreaterThan(0);
  });

  it('allows shared stylesheet class rules and <style> blocks', () => {
    const source = `
      const rule = \`.\${id}{-webkit-mask-image:url(#\${id});mask-image:url(#\${id})}\`;
      // style="mask-image:url(#ignored)"
      <span class="mask-icon ao-mi-0" style="width:14px;height:14px"></span>
      <style>
        .fade {
          -webkit-mask-image: linear-gradient(to bottom, #000, transparent);
          mask-image: linear-gradient(to bottom, #000, transparent);
        }
      </style>
    `;
    expect(findInlineMaskImageFindings(source)).toEqual([]);
  });
});

describe('direct .animate() source scan', () => {
  it('catches direct .animate(), indirect/bracketed calls, and WAAPI constructors', () => {
    expect(findDirectAnimateCalls('el.animate([{ opacity: 0 }], { duration: 100 });')).toHaveLength(1);
    expect(findDirectAnimateCalls('el?.animate([{ opacity: 0 }]);')).toHaveLength(1);
    expect(findDirectAnimateCalls('el.animate?.([{ opacity: 0 }]);')).toHaveLength(1);
    expect(findDirectAnimateCalls('el.animate.call(el, [{ opacity: 0 }]);')).toHaveLength(1);
    expect(findDirectAnimateCalls('el.animate.apply(el, [frames]);')).toHaveLength(1);
    expect(findDirectAnimateCalls('const fn = el.animate.bind(el);')).toHaveLength(1);
    expect(findDirectAnimateCalls("el['animate']([{ opacity: 0 }]);")).toHaveLength(1);
    expect(findDirectAnimateCalls('el["animate"].call(el, frames);')).toHaveLength(1);
    expect(findDirectAnimateCalls('new Animation(effect, document.timeline);')).toHaveLength(1);
    expect(findDirectAnimateCalls('new KeyframeEffect(el, frames, opts);')).toHaveLength(1);
    expect(findDirectAnimateCalls('const x = `${el.animate([])}`;')).toHaveLength(1);
    expect(findDirectAnimateCalls(
      '<script lang="ts">card.animate([{ transform: "none" }]);</script><button onclick={() => el.animate([])}>Go</button>',
    )).toHaveLength(2);
  });

  it('ignores comments, strings, regexes, and standalone animate()', () => {
    const tsSource = `
      // el.animate([{ opacity: 0 }]); new Animation(); new KeyframeEffect();
      /* card.animate([]); */
      const msg = "el.animate([]) new Animation()";
      const single = 'el.animate([]) new KeyframeEffect()';
      const tpl = \`el.animate([]) \${ok} el.animate([])\`;
      const re = /\\.animate\\(/;
      function animate() {}
      animate();
    `;
    expect(findDirectAnimateCalls(tsSource)).toEqual([]);

    const svelteSource = `
      <!-- <button onclick={() => el.animate([])}>ignored</button> -->
      <script lang="ts">
        // card.animate([])
        const hint = "call el.animate([]) via animateAndRelease";
      </script>
      <div title="el.animate([])"></div>
      <style>/* el.animate([]) */</style>
    `;
    expect(findDirectAnimateCalls(svelteSource)).toEqual([]);
  });
});

describe('inline CSS custom-property source scan', () => {
  it.each([
    ['Svelte style:-- directive', '<div style:--rail-w="{w}px"></div>', 'Svelte custom-property style directive'],
    ['Svelte component --prop="..."', '<Child --card-bg="red" />', 'Svelte component custom-property prop'],
    ['Svelte component --prop={expr}', '<Child --card-bg={bg} />', 'Svelte component custom-property prop'],
    ['static inline style attribute', '<div style="--scroll-top-fade-depth: 24px"></div>', 'inline style attribute custom property'],
    ['interpolated inline style attribute', '<div style="--gutter-w: {gutter}ch"></div>', 'inline style attribute custom property'],
    ['template-expression inline style attribute', '<div style={`right:${px}px;--scroll-top-fade-depth:${depth}px`}></div>', 'inline style attribute custom property'],
    ['DOM setProperty', "el.style.setProperty('--fade-left', '12px');", 'DOM custom-property setProperty'],
    ['DOM template setProperty', 'el.style.setProperty(`--${name}`, value);', 'DOM custom-property setProperty'],
    ['bare CSSStyleDeclaration setProperty', "style.setProperty('--ambient-glow-t', glowT);", 'DOM custom-property setProperty'],
    ['non-literal style.setProperty', 'el.style.setProperty(PROP_NAME, value);', 'DOM non-literal style.setProperty'],
    ['non-literal template style.setProperty', 'el.style.setProperty(`${prop}`, value);', 'DOM non-literal style.setProperty'],
  ])('flags %s', (_label, source, expectedKind) => {
    expect(findInlineCustomPropertyFindings(source).map((finding) => finding.kind)).toContain(expectedKind);
  });

  it('counts multiple custom properties in one inline style attribute', () => {
    const findings = findInlineCustomPropertyFindings(
      '<span style="--working-sprite-aspect:{aspect};--working-sprite-frames:{sprite.frames}"></span>',
    );
    expect(findings).toHaveLength(2);
  });

  it('ignores comments, <style> blocks, standard literal setProperty, Tailwind arbitrary classes, shared stylesheets, and var() reads', () => {
    const source = `
      // el.style.setProperty('--ignored', '1');
      // el.style.setProperty(PROP_NAME, '1');
      /* style="--ignored: 1" */
      <!-- <div style:--ignored="1" style="--ignored: 1"></div> <Child --ignored="1" /> -->
      el.style.setProperty('font-size', '14px');
      el.style.setProperty('-webkit-line-clamp', '2');
      const rule = \`.\${className}{--composer-height:\${px}px}\`;
      <div class="[--card-pad-bottom:0.625rem]" style="width: var(--gutter-w); bottom: calc(var(--composer-height, 0px) + 0.5rem);"></div>
      <style>
        .box { --local-var: 1px; }
      </style>
    `;
    expect(findInlineCustomPropertyFindings(source)).toEqual([]);
    expect(findInlineCustomPropertyFindings('const arg = " --flag=\\"value\\"";', { svelte: false })).toEqual([]);
  });
});

describe('Svelte style: directive source scan', () => {
  it.each([
    ['style:top', '<div style:top="0px"></div>'],
    ['style:visibility', '<div style:visibility={hidden ? "hidden" : undefined}></div>'],
    ['style:min-height', '<div style:min-height="{h}px"></div>'],
    ['style:--custom', '<div style:--depth="20px"></div>'],
    ['style:color|important', '<div style:color|important="red"></div>'],
    ['shorthand style:color', '<div style:color></div>'],
  ])('flags %s', (_label, source) => {
    expect(findStyleDirectiveFindings(source)).toHaveLength(1);
  });

  it('ignores comments, <script>, <style>, and plain style="..." attributes', () => {
    const source = `
      <!-- <div style:top="0px" style:visibility="hidden"></div> -->
      <script lang="ts">
        // style:top="0px"
        const doc = 'style:visibility={hidden}';
      </script>
      <div style="top: 0px; visibility: hidden;"></div>
      <style>
        /* style:top="0px" */
        .row { top: 0; }
      </style>
    `;
    expect(findStyleDirectiveFindings(source)).toEqual([]);
  });
});

import { describe, expect, it, vi } from 'vitest';
import { seededRandom } from '../../../../test/helpers/seededRandom';
import { createProvenAppend, markdownAppend, markdownText } from '../../../markdown';
import { RawJsonFenceFormatter } from './rawJsonFence';

// A workflow-envelope-shaped document on ONE line: nested objects and
// arrays, empty containers, strings holding every delimiter the printer
// reacts to (braces, brackets, commas, colons, escaped quotes, backslashes,
// backticks, underscores) and the markdown characters that caused the
// original restyle flash.
const ENVELOPE =
  '{"phase":"review","status":"ok","summary":"Use `make check` and _never_ `git reset`","files":[{"path":"a/b_c.ts","notes":[]},{"path":"d{}.go","notes":["has \\"quotes\\" and \\\\ back\\\\slashes","{not:json}","[1,2,3]"]}],"counts":{"errors":0,"warnings":12,"ratio":-1.5},"flags":[true,false,null],"empty":{},"nested":{"deep":{"deeper":{"deepest":["x"]}}}}';

const ENVELOPE_PRETTY = [
  '{',
  '  "phase": "review",',
  '  "status": "ok",',
  '  "summary": "Use `make check` and _never_ `git reset`",',
  '  "files": [',
  '    {',
  '      "path": "a/b_c.ts",',
  '      "notes": []',
  '    },',
  '    {',
  '      "path": "d{}.go",',
  '      "notes": [',
  '        "has \\"quotes\\" and \\\\ back\\\\slashes",',
  '        "{not:json}",',
  '        "[1,2,3]"',
  '      ]',
  '    }',
  '  ],',
  '  "counts": {',
  '    "errors": 0,',
  '    "warnings": 12,',
  '    "ratio": -1.5',
  '  },',
  '  "flags": [',
  '    true,',
  '    false,',
  '    null',
  '  ],',
  '  "empty": {},',
  '  "nested": {',
  '    "deep": {',
  '      "deeper": {',
  '        "deepest": [',
  '          "x"',
  '        ]',
  '      }',
  '    }',
  '  }',
  '}',
].join('\n');

function randomJsonRoots(seed: number, count: number): unknown[] {
  const random = seededRandom(seed);
  const scalar = (): null | boolean | number | string => {
    switch (random(4)) {
      case 0: return null;
      case 1: return random(2) === 1;
      case 2: return ((random(2_000_001)) - 1_000_000) / 100;
      default: return [
        'plain', 'quote " slash \\', 'line\nfeed', 'café 漢字 😀',
        '{}[],:`_*', '', 'tabs\tand\rreturns',
      ][random(7)];
    }
  };
  const value = (depth: number): unknown => {
    if (depth === 0 || random(3) === 0) return scalar();
    if (random(2) === 0) {
      return Array.from({ length: random(5) }, () => value(depth - 1));
    }
    const object: Record<string, unknown> = {};
    const keys = ['alpha', 'b"eta', 'slash\\key', 'unicode-漢', 'empty'];
    for (let index = 0, length = random(5); index < length; index++) {
      object[`${keys[random(keys.length)]}-${index}`] = value(depth - 1);
    }
    return object;
  };

  const roots: unknown[] = [];
  for (let index = 0; index < count; index++) {
    // Object roots are always classified. Array roots start with a string,
    // object, array, or are empty, matching the intentional citation guard.
    if (random(2) === 0) {
      roots.push({ root: value(4), index });
    } else {
      const first = [String(index), { index }, [index]][random(3)];
      roots.push(random(5) === 0
        ? []
        : [first, ...Array.from({ length: random(5) }, () => value(3))]);
    }
  }
  return roots;
}

function settled(source: string): string {
  return markdownText(new RawJsonFenceFormatter().render(source, false).source);
}

function classifies(source: string): boolean {
  return new RawJsonFenceFormatter().render(source, true).rawJson;
}

describe('raw JSON detection', () => {
  it('accepts the shapes a schema answer starts with', () => {
    for (const s of ['{"a":1}', '{}', '[{"a":1}]', '["a"]', '[[1]]', '[]', '  \n{"a":1}', '{', '[', '{ \n "a": 1 }']) {
      expect(classifies(s), s).toBe(true);
    }
  });

  it('rejects prose, fenced code, and things that merely start with a brace', () => {
    for (const s of ['', '   ', 'hello', '```json\n{"a":1}\n```', '{a: 1}', '[1, 2]', '{{template}}', '- item', '{ foo']) {
      expect(classifies(s), s).toBe(false);
    }
  });
});

describe('RawJsonFenceFormatter', () => {
  it('returns a non-JSON source unchanged, same identity', () => {
    const f = new RawJsonFenceFormatter();
    const prose = 'Just **prose** with `code`.';
    expect(markdownText(f.render(prose, true).source)).toBe(prose);
    expect(markdownText(f.render(prose, false).source)).toBe(prose);
  });

  it('pretty-prints a single-line document into a closed json fence', () => {
    expect(settled(ENVELOPE)).toBe('```json\n' + ENVELOPE_PRETTY + '\n```');
  });

  it('round-trips: the formatted text parses back to the same value', () => {
    const body = settled(ENVELOPE).slice('```json\n'.length, -'\n```'.length);
    expect(JSON.parse(body)).toEqual(JSON.parse(ENVELOPE));
  });

  it('normalizes already-pretty input to the same output', () => {
    expect(settled(JSON.stringify(JSON.parse(ENVELOPE), null, 4))).toBe(settled(ENVELOPE));
    expect(settled('\n\n' + ENVELOPE + '\n')).toBe('```json\n' + ENVELOPE_PRETTY + '\n```\n');
  });

  it('keeps empty containers and scalars-only roots inline', () => {
    expect(settled('{}')).toBe('```json\n{}\n```');
    expect(settled('[]')).toBe('```json\n[]\n```');
    expect(settled('[[],{}]')).toBe('```json\n[\n  [],\n  {}\n]\n```');
  });

  it('leaves an open fence while streaming and closes it once settled', () => {
    const f = new RawJsonFenceFormatter();
    expect(markdownText(f.render('{"a":', true).source)).toBe('```json\n{\n  "a": ');
    expect(markdownText(f.render('{"a":1', true).source)).toBe('```json\n{\n  "a": 1');
    expect(markdownText(f.render('{"a":1', false).source)).toBe('```json\n{\n  "a": 1\n```');
  });

  it('closes the fence when the root closes and passes trailing text through as markdown', () => {
    const f = new RawJsonFenceFormatter();
    expect(markdownText(f.render('{"a":1}', true).source)).toBe('```json\n{\n  "a": 1\n}\n```');
    expect(markdownText(f.render('{"a":1}\n\nAll **done**.', true).source)).toBe(
      '```json\n{\n  "a": 1\n}\n```\n\nAll **done**.',
    );
    // Settling adds nothing: the fence is already closed.
    expect(markdownText(f.render('{"a":1}\n\nAll **done**.', false).source)).toBe(
      '```json\n{\n  "a": 1\n}\n```\n\nAll **done**.',
    );

    const inlineTail = new RawJsonFenceFormatter();
    expect(markdownText(inlineTail.render('{"a":1} All **done**.', true).source)).toBe(
      '```json\n{\n  "a": 1\n}\n```\n All **done**.',
    );
  });

  it('is prefix-stable over every prefix of the document, fresh and incremental', () => {
    const full = settled(ENVELOPE);
    const incremental = new RawJsonFenceFormatter();
    for (let n = 1; n <= ENVELOPE.length; n += 1) {
      const prefix = ENVELOPE.slice(0, n);
      const fresh = markdownText(new RawJsonFenceFormatter().render(prefix, true).source);
      expect(full.startsWith(fresh), `fresh prefix ${n}`).toBe(true);
      expect(markdownText(incremental.render(prefix, true).source), `incremental prefix ${n}`).toBe(fresh);
    }
    expect(markdownText(incremental.render(ENVELOPE, false).source)).toBe(full);
  });

  it('consumes proven append deltas without scanning the growing source', () => {
    const expected = settled(ENVELOPE);
    const incremental = new RawJsonFenceFormatter();
    const startsWith = vi.spyOn(String.prototype, 'startsWith')
      .mockImplementation(() => {
        throw new Error('append proof fell back to a prefix scan');
      });
    let source = '';
    try {
      for (const delta of ENVELOPE) {
        const append = createProvenAppend(source, delta);
        source = append.next;
        incremental.render(append, true);
      }
      const final = incremental.render(source, false);
      expect(final.rawJson).toBe(true);
      expect(markdownText(final.source)).toBe(expected);
    } finally {
      startsWith.mockRestore();
    }
  });

  it('rejects stale and fabricated append proofs and rebuilds from the source', () => {
    const formatter = new RawJsonFenceFormatter();
    const initial = createProvenAppend('', '{"a"');
    expect(markdownText(formatter.render(initial, true).source)).toBe(
      '```json\n{\n  "a"',
    );

    const startsWith = vi.spyOn(String.prototype, 'startsWith');
    try {
      const stale = createProvenAppend('{"a', '":1');
      const next = stale.next;
      expect(markdownText(formatter.render(stale, true).source)).toBe(
        '```json\n{\n  "a": 1',
      );
      expect(startsWith).toHaveBeenCalled();

      startsWith.mockClear();
      const fabricated = {
        previous: next,
        delta: '}',
        next: `${next}}`,
      } as unknown as ReturnType<typeof createProvenAppend>;
      expect(markdownText(formatter.render(fabricated, true).source)).toBe(
        '```json\n{\n  "a": 1\n}\n```',
      );
      expect(startsWith).toHaveBeenCalled();
    } finally {
      startsWith.mockRestore();
    }
  });

  it('does not carry append output lineage across an authoritative rewrite', () => {
    const formatter = new RawJsonFenceFormatter();
    const first = createProvenAppend('', '{"a":1}');
    const initial = formatter.render(first, true);
    expect(markdownAppend(initial.source)?.next).toBe('```json\n{\n  "a": 1\n}\n```');

    const rewritten = '{"replacement":[true,false]}';
    const reset = formatter.render(rewritten, true);
    expect(reset.source).toBe(
      '```json\n{\n  "replacement": [\n    true,\n    false\n  ]\n}\n```',
    );
    expect(markdownAppend(reset.source)).toBeUndefined();

    const append = createProvenAppend(rewritten, '\n\nDone.');
    const resumed = formatter.render(append, true);
    expect(markdownText(resumed.source)).toBe(
      '```json\n{\n  "replacement": [\n    true,\n    false\n  ]\n}\n```\n\nDone.',
    );
    expect(markdownAppend(resumed.source)?.delta).toBe('\n\nDone.');
  });

  it('classifies prose once and can reject a tentative JSON opener by delta', () => {
    const prose = new RawJsonFenceFormatter();
    const first = createProvenAppend('', 'J');
    expect(prose.render(first, true).source).toBe(first);
    const rest = createProvenAppend('J', 'ust prose');
    const result = prose.render(rest, true);
    expect(result.source).toBe(rest);
    expect(result.rawJson).toBe(false);

    const tentative = new RawJsonFenceFormatter();
    const opened = tentative.render(createProvenAppend('', '{'), true);
    expect(markdownText(opened.source)).toBe('```json\n{');
    expect(opened.rawJson).toBe(true);
    expect(tentative.render(createProvenAppend('{', 'a'), true)).toEqual({
      source: '{a', rawJson: false,
    });
  });

  it('emits the exact formatted suffix for every proven JSON append', () => {
    const formatter = new RawJsonFenceFormatter();
    const source = '{"a":[1,2],"b":{}}';
    let input = '';
    let output = '';
    for (const delta of source) {
      const sourceAppend = createProvenAppend(input, delta);
      input = sourceAppend.next;
      const { source: rendered } = formatter.render(sourceAppend, true);
      const append = markdownAppend(rendered);
      expect(append?.previous).toBe(output);
      expect(append?.next).toBe(markdownText(rendered));
      output += append?.delta ?? '';
      expect(output).toBe(markdownText(rendered));
    }
  });

  it('withholds append proof when an open JSON fence changes streaming mode', () => {
    const formatter = new RawJsonFenceFormatter();
    const start = createProvenAppend('', '{');
    const closed = formatter.render(start, false).source;
    expect(markdownAppend(closed)?.next.endsWith('\n```')).toBe(true);

    const next = createProvenAppend(start.next, '"a"');
    const extended = formatter.render(next, false).source;
    expect(markdownAppend(extended)).toBeUndefined();
    expect(markdownText(extended).endsWith('\n```')).toBe(true);

    const opened = formatter.render(next.next, true).source;
    expect(markdownAppend(opened)).toBeUndefined();
    expect(markdownText(opened).endsWith('\n```')).toBe(false);

    const more = createProvenAppend(next.next, ':1');
    const resumed = formatter.render(more, true).source;
    expect(markdownAppend(resumed)?.previous).toBe(opened);
    expect(markdownAppend(resumed)?.delta).toBe(': 1');

    const settled = formatter.render(more.next, false).source;
    expect(markdownAppend(settled)).toBeUndefined();
    expect(markdownText(settled).endsWith('\n```')).toBe(true);
  });

  it('round-trips randomized nested JSON across irregular proven appends', () => {
    for (const [rootIndex, root] of randomJsonRoots(0x5eedc0de, 96).entries()) {
      const source = JSON.stringify(root);
      const final = settled(source);
      const formatter = new RawJsonFenceFormatter();
      let input = '';
      let offset = 0;
      const chunk = seededRandom((rootIndex + 1) * 0x9e3779b1);
      while (offset < source.length) {
        const end = Math.min(source.length, offset + 1 + chunk(17));
        const delta = source.slice(offset, end);
        const append = createProvenAppend(input, delta);
        input = append.next;
        const streaming = formatter.render(append, true).source;
        expect(markdownAppend(streaming)?.next).toBe(markdownText(streaming));
        expect(final.startsWith(markdownText(streaming)), `root ${rootIndex}, byte ${end}`).toBe(true);
        offset = end;
      }
      const rendered = markdownText(formatter.render(input, false).source);
      expect(rendered).toBe(final);
      const body = rendered.slice('```json\n'.length, -'\n```'.length);
      expect(JSON.parse(body)).toEqual(root);
    }
  });

  it('is prefix-stable across trailing prose too', () => {
    const source = ENVELOPE + '\n\nNote: `x_y` _and_ more.';
    const full = markdownText(new RawJsonFenceFormatter().render(source, false).source);
    const incremental = new RawJsonFenceFormatter();
    for (let n = ENVELOPE.length - 5; n <= source.length; n += 1) {
      const out = markdownText(incremental.render(source.slice(0, n), true).source);
      expect(full.startsWith(out), `prefix ${n}`).toBe(true);
    }
  });

  it('restarts from scratch when the source is not an extension of the previous one', () => {
    const f = new RawJsonFenceFormatter();
    f.render('{"a":1', true);
    expect(markdownText(f.render('{"b":2}', false).source)).toBe(settled('{"b":2}'));
    expect(markdownText(f.render('{"b"', true).source)).toBe('```json\n{\n  "b"');
  });

  it('recovers after a row flips between JSON and prose', () => {
    const f = new RawJsonFenceFormatter();
    f.render('{"a":1}', false);
    expect(markdownText(f.render('plain', false).source)).toBe('plain');
    expect(markdownText(f.render('{"a":1}', false).source)).toBe(settled('{"a":1}'));
  });

  it('never throws on malformed input and always closes the fence', () => {
    for (const s of ['{"a":}', '{"a":1}}}', '[{"a":1', '{"a":"\\', '{"a",,,}', '{"a":1]']) {
      const out = settled(s);
      expect(out.startsWith('```json\n'), s).toBe(true);
      expect(out.includes('\n```'), s).toBe(true);
    }
    // Extra closers after the root are trailing text, not JSON: they
    // pass through after the closed fence like any other tail.
    expect(settled('{"a":1}}}')).toBe('```json\n{\n  "a": 1\n}\n```\n}}');
  });
});

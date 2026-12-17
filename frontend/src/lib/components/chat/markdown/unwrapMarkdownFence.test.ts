import { describe, expect, it, vi } from 'vitest';
import { createProvenAppend, markdownAppend, markdownText } from '../../../markdown';
import { MarkdownFenceUnwrapper, unwrapMarkdownFence } from './unwrapMarkdownFence';

describe('unwrapMarkdownFence', () => {
  it('unwraps a ```markdown fence with inner ```go blocks', () => {
    const input = [
      '```markdown',
      '',
      '## Heading',
      '',
      'Some text.',
      '',
      '```go',
      'func main() {}',
      '```',
      '',
      'More text.',
      '',
      '```',
    ].join('\n');

    const result = unwrapMarkdownFence(input);
    expect(result).toBe(
      [
        '## Heading',
        '',
        'Some text.',
        '',
        '```go',
        'func main() {}',
        '```',
        '',
        'More text.',
      ].join('\n'),
    );
  });

  it('leaves content alone when there is no inner fence', () => {
    const input = ['```markdown', '', 'Just some text with no code blocks.', '', '```'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  it('leaves content alone when the closing fence is missing (mid-stream)', () => {
    const input = ['```markdown', '# Title', '```go', 'code', '```', 'More text.'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  it('leaves content alone when the closing fence count is less than the opener', () => {
    const input = ['````markdown', '# Title', '```go', 'code', '```', '``'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  it('handles a 4-backtick wrapper', () => {
    const input = ['````markdown', '# Title', '```go', 'code', '```', '````'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(['# Title', '```go', 'code', '```'].join('\n'));
  });

  it('preserves the body inner fenced blocks verbatim', () => {
    const input = [
      '```markdown',
      '',
      '```go',
      'func main() {}',
      '```',
      '',
      '```typescript',
      'const x = 1;',
      '```',
      '',
      '```',
    ].join('\n');

    const result = unwrapMarkdownFence(input);
    expect(result).toContain('```go');
    expect(result).toContain('```typescript');
    expect(result).toContain('func main() {}');
    expect(result).toContain('const x = 1;');
  });

  it('handles trailing whitespace after the closing fence', () => {
    const input = ['```markdown', '# Title', '```go', 'code', '```', '```   '].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(['# Title', '```go', 'code', '```'].join('\n'));
  });

  it('handles a closing fence with more backticks than the opener', () => {
    const input = ['```markdown', '# Title', '```go', 'code', '```', '`````'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(['# Title', '```go', 'code', '```'].join('\n'));
  });

  it('returns empty string for empty input', () => {
    expect(unwrapMarkdownFence('')).toBe('');
  });

  it('returns input unchanged when source is plain text', () => {
    const input = 'Hello world.\n\nSome more text.';
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  it('does not rescan a growing source after its opener is ruled out', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    expect(unwrapper.render('Ordinary prose ', true)).toBe('Ordinary prose ');

    const append = createProvenAppend('Ordinary prose ', 'continues\n');
    const exec = vi.spyOn(RegExp.prototype, 'exec');
    try {
      const output = unwrapper.render(append, true);
      expect(exec.mock.calls.some(([text]) => text === append.next)).toBe(false);
      expect(output).toBe(append);
    } finally {
      exec.mockRestore();
    }
  });

  it('skips full-source closer checks for inline code and recognizes a split fence', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    const start = '````md\n```go\ncode\n```\nSee';
    unwrapper.render(start, true);
    const inline = createProvenAppend(start, ' `name`');
    const scan = vi.spyOn(String.prototype, 'lastIndexOf');
    try {
      const output = unwrapper.render(inline, true);
      expect(scan.mock.contexts).not.toContain(inline.next);
      expect(output).toBe(inline);
    } finally {
      scan.mockRestore();
    }
    let source = inline.next;
    for (const chunk of ['\n`', '`', '`']) {
      const append = createProvenAppend(source, chunk);
      expect(unwrapper.render(append, true)).toBe(append);
      source = append.next;
    }
    expect(unwrapper.render(createProvenAppend(source, '`'), true)).toBe('```go\ncode\n```\nSee `name`');
  });

  it('reconsiders a ruled-out source after an authoritative rewrite', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    unwrapper.render('Ordinary prose', true);
    const wrapper = ['```markdown', '# Title', '```go', 'code', '```', '```'].join('\n');
    expect(unwrapper.render(wrapper, false)).toBe(
      ['# Title', '```go', 'code', '```'].join('\n'),
    );
  });

  it('clears append lineage when the same source is rendered authoritatively', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    const first = createProvenAppend('', 'Plain prose');
    expect(unwrapper.render(first, true)).toBe(first);
    expect(unwrapper.render('Plain prose', true)).toBe('Plain prose');

    const second = createProvenAppend('Plain prose', ' continues');
    expect(unwrapper.render(second, true)).toBe(second);
  });

  it('keeps a streamed wrapper unwrapped after its inner fence closes', () => {
    const source = [
      '```markdown',
      '# Title',
      '```go',
      'code',
      '```',
      'Prose after the inner fence.',
      '```',
    ].join('\n');
    const unwrapper = new MarkdownFenceUnwrapper();
    let previous = '';
    let unwrapped = false;
    for (let length = 1; length <= source.length; length++) {
      const prefix = source.slice(0, length);
      const append = createProvenAppend(previous, source[length - 1]);
      const output = markdownText(unwrapper.render(append, true));
      if (output !== prefix) unwrapped = true;
      if (unwrapped) {
        expect(output, `prefix length ${length}`).not.toMatch(/^```markdown/);
      }
      previous = prefix;
    }
    expect(unwrapped).toBe(true);
    expect(unwrapper.render(source, false)).toBe(
      [
        '# Title',
        '```go',
        'code',
        '```',
        'Prose after the inner fence.',
      ].join('\n'),
    );
  });

  it('revisits only the withheld lines when prose continues past an inner closer', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    const body = 'A finished line.\n'.repeat(128) + '```go\ncode';
    const first = '```markdown\n' + body + '\n```';
    expect(unwrapper.render(first, true)).toBe(body);

    const prose = createProvenAppend(first, '\nMore prose');
    const inline = createProvenAppend(prose.next, ' `');
    const split = vi.spyOn(String.prototype, 'split');
    try {
      const continued = unwrapper.render(prose, true);
      const next = unwrapper.render(inline, true);
      expect(split.mock.contexts.some(text => String(text).length >= body.length)).toBe(false);
      expect(markdownAppend(continued)?.delta).toBe('\n```\nMore prose');
      expect(markdownAppend(next)?.delta).toBe(' `');
    } finally {
      split.mockRestore();
    }
  });

  it('withholds partial outer closers without shrinking an active body', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    const chunks = [
      '````markdown\n\n# Title\n\n```go\ncode\n```\n\n',
      'More prose.\n\n',
      '`',
      '``',
      '`',
      '   ',
    ];
    let source = '';
    let previousOutput = '';
    let activated = false;
    for (const chunk of chunks) {
      const append = createProvenAppend(source, chunk);
      source = append.next;
      const output = markdownText(unwrapper.render(append, true));
      const wasActivated = activated;
      if (output !== source) activated = true;
      if (wasActivated && previousOutput) {
        expect(output.startsWith(previousOutput)).toBe(true);
      }
      previousOutput = output;
    }
    expect(activated).toBe(true);
    expect(unwrapper.render(source, false)).toBe(
      ['# Title', '', '```go', 'code', '```', '', 'More prose.'].join('\n'),
    );
  });

  it('keeps the sticky interpretation without an append proof', () => {
    const unwrapper = new MarkdownFenceUnwrapper();
    const innerClosed = ['```markdown', '# Title', '```go', 'code', '```'].join('\n');
    expect(unwrapper.render(innerClosed, true)).toBe(
      ['# Title', '```go', 'code'].join('\n'),
    );
    expect(markdownText(unwrapper.render(`${innerClosed}\nMore prose.`, true))).toBe(
      ['# Title', '```go', 'code', '```', 'More prose.'].join('\n'),
    );
  });

  it('returns a message that starts with inline code unchanged', () => {
    const input = '`useTailWindow` is the hook in question.\n\nIt cuts at line starts.\n\n```go\ncode\n```';
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  it('returns a single-line inline-code message with no newline unchanged', () => {
    const input = '`flag` ' + 'prose '.repeat(500);
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  it('returns an indented non-opener first line unchanged', () => {
    const input = ' x `tick`\n```markdown\n```go\ncode\n```\n```';
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  // Three is the guard boundary: the opener sits within the first four characters.
  it.each([1, 3])('unwraps an opener preceded by %i blank lines', (blanks) => {
    const input = [...Array<string>(blanks).fill(''), '```markdown', '# Title', '```go', 'code', '```', '```'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(['# Title', '```go', 'code', '```'].join('\n'));
  });

  it('leaves an opener beyond the first four characters unchanged (guard shape)', () => {
    const input = ['', '', '', '', '```markdown', '```go', 'code', '```', '```'].join('\n');
    expect(unwrapMarkdownFence(input)).toBe(input);
  });

  describe('opener shapes', () => {
    const docFor = (opener: string, closer: string): string =>
      [opener, '# Title', '```go', 'code', '```', closer].join('\n');

    const unwrapped = ['# Title', '```go', 'code', '```'].join('\n');

    const accepted: Array<[string, string, string]> = [
      ['plain opener', '```markdown', '```'],
      ['short alias', '```md', '```'],
      ['uppercase', '```MARKDOWN', '```'],
      ['mixed case alias', '```Md', '```'],
      ['one leading space', ' ```markdown', '```'],
      ['three leading spaces', '   ```markdown', '```'],
      ['three leading spaces on opener and closer', '   ```markdown', '   ```'],
      ['trailing spaces', '```markdown   ', '```'],
      ['trailing tab', '```markdown\t', '```'],
      ['trailing carriage return', '```markdown\r', '```'],
      ['five-backtick fence', '`````markdown', '`````'],
    ];

    const rejected: Array<[string, string]> = [
      ['no language tag', '```'],
      ['two backticks', '``md'],
      ['wrong language', '```markdwn'],
      ['tag with suffix', '```mdx'],
      ['long tag with suffix', '```markdownx'],
      ['tilde fence', '~~~markdown'],
      ['tab indentation', '\t```markdown'],
      ['inline content after tag', '```markdown # heading'],
    ];

    for (const [name, opener, closer] of accepted) {
      it(`accepts: ${name}`, () => {
        expect(unwrapMarkdownFence(docFor(opener, closer))).toBe(unwrapped);
      });
    }

    for (const [name, opener] of rejected) {
      it(`rejects: ${name}`, () => {
        const input = docFor(opener, '```');
        expect(unwrapMarkdownFence(input)).toBe(input);
      });
    }
  });
});

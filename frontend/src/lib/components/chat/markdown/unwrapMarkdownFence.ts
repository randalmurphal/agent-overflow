import {
  createProvenAppend,
  markdownText,
  resolveMarkdownAppend,
  type MarkdownSource,
  type ProvenAppend,
} from '../../../markdown';

interface MarkdownWrapperOpener {
  bodyStart: number;
  fenceLength: number;
}

// Pending wrappers only need enough context to recognize a split fence.
// Active wrappers keep displaying their body even if more prose follows
// what looked like the outer closer.
type PendingWrapper = MarkdownWrapperOpener & { suffix: string };
type ActiveWrapper = MarkdownWrapperOpener & { held: string };

// The first backtick must fall in positions 0..3, including any leading
// blank lines. A newline at position 3 or later settles the opener. Until
// then inspect only the new bytes once the first four are known.
function checkOpener(source: string, append?: ProvenAppend): PendingWrapper | 'plain' | 'checking' {
  const previous = append?.previous.length ?? 0;
  if (previous <= 3 && !/^\s{0,3}(?:`|$)/.test(source)) return 'plain';
  if (!(append?.delta ?? source).includes('\n', Math.max(0, 3 - previous))) return 'checking';
  const match = /^(?:\s*\n)? {0,3}(`{3,})(?:markdown|md)[^\S\n]*\n/i.exec(source);
  return match ? { bodyStart: match[0].length, fenceLength: match[1].length, suffix: '' } : 'plain';
}

// Reading even the last code unit of the whole source can flatten a
// growing string. Ordinary inline backticks cannot close a fence.
function mayClose(wrapper: PendingWrapper, change: string): boolean {
  const tail = wrapper.suffix + change;
  wrapper.suffix = tail.slice(-2);
  return tail.includes('```');
}

// An ordinary markdown example is verbatim code. Only unwrap an outer
// fence when its body contains another fence and the outer closer fits.
function closedBody(source: string, opener: MarkdownWrapperOpener): string | undefined {
  let end = source.length;
  while (end > opener.bodyStart && /\s/.test(source[end - 1])) end--;
  if (source[end - 1] !== '`') return;
  const lineStart = source.lastIndexOf('\n', end - 1) + 1;
  if (lineStart <= opener.bodyStart) return;
  const closer = /^ {0,3}(`{3,})$/.exec(source.slice(lineStart, end));
  if (!closer || closer[1].length < opener.fenceLength) return;
  const body = source.slice(opener.bodyStart, lineStart - 1);
  return /(?:^|\n) {0,3}`{3}/.test(body) ? body : undefined;
}

function settledBody(source: string, opener: MarkdownWrapperOpener): string {
  const body = closedBody(source, opener);
  if (body === undefined) return source;
  // Drop at most one blank line of padding on either side.
  const first = body.indexOf('\n');
  const last = body.lastIndexOf('\n');
  const start = first >= 0 && !body.slice(0, first).trim() ? first + 1 : 0;
  const end = last >= 0 && !body.slice(last + 1).trim() ? last : body.length;
  return body.slice(start, end);
}

function isOuterCloserPrefix(line: string): boolean {
  return /^ {0,3}`+[\t\r ]*$/.test(line);
}

/**
 * Body projection after a live wrapper has been positively identified.
 *
 * A trailing backtick-only line is withheld even while it is shorter than
 * the outer fence. It may become the wrapper closer on the next byte. If it
 * was an inner closer, incomplete-markdown sealing renders the same code
 * block until following prose proves the line belongs to the body and the
 * withheld bytes append. Up to two trailing blank lines are withheld for the
 * same reason: the settled normalizer drops one padding line before the outer
 * closer, so emitting it early would require a later source shrink.
 */
function streamingWrapperBody(text: string, continuing: boolean) {
  const lines = text.split('\n');
  const start = !continuing && lines[0].trim() === '' ? 1 : 0;
  // On append the first fragment continues a line already shown. Only
  // subsequent lines can become padding or an outer closer.
  const floor = continuing ? 1 : start;
  let last = lines.length - 1;
  while (last >= floor && !lines[last].trim()) last--;

  let end = lines.length;
  if (last >= floor && isOuterCloserPrefix(lines[last])) {
    end = last;
    if (end > floor && !lines[end - 1].trim()) end--;
  } else {
    end = Math.max(floor, last + 1, end - 2);
  }
  const visible = lines.slice(start, end).join('\n');
  const offset = start === 1 ? lines[0].length + 1 : 0;
  return { visible, held: text.slice(offset + visible.length) };
}

/**
 * Stateful wrapper normalization for an append-only streaming source. Once
 * its first line cannot become a markdown wrapper, later proven appends return
 * by identity without probing the growing string. A rewrite clears that fact.
 */
export class MarkdownFenceUnwrapper {
  private previousSource = '';
  private previousOutput = '';
  private previousStreaming = false;
  private wrapper: 'checking' | 'plain' | PendingWrapper | ActiveWrapper = 'checking';

  render(input: MarkdownSource, streaming: boolean): MarkdownSource {
    const source = markdownText(input);
    if (source === this.previousSource && streaming === this.previousStreaming) {
      return this.previousOutput;
    }
    const append = resolveMarkdownAppend(input, this.previousSource);
    if (!append && source !== this.previousSource) this.wrapper = 'checking';
    if (this.wrapper === 'checking') this.wrapper = checkOpener(source, append);
    const wrapper = this.wrapper;
    let output: MarkdownSource = source;
    if (typeof wrapper === 'object') {
      if (!streaming) {
        output = settledBody(source, wrapper);
        if ('held' in wrapper) wrapper.held = '';
      } else if ('held' in wrapper && this.previousStreaming && append) {
        const { visible, held } = streamingWrapperBody(wrapper.held + append.delta, true);
        wrapper.held = held;
        output = visible ? createProvenAppend(this.previousOutput, visible) : this.previousOutput;
      } else if (
        'held' in wrapper ||
        (mayClose(wrapper, append && this.previousStreaming ? append.delta : source) &&
          closedBody(source, wrapper) !== undefined)
      ) {
        const { visible, held } = streamingWrapperBody(source.slice(wrapper.bodyStart), false);
        this.wrapper = { bodyStart: wrapper.bodyStart, fenceLength: wrapper.fenceLength, held };
        output = visible;
      }
    }
    if (append && output === source && this.previousOutput === this.previousSource) {
      output = append;
    }
    this.previousSource = source;
    this.previousOutput = markdownText(output);
    this.previousStreaming = streaming;
    return output;
  }
}

export function unwrapMarkdownFence(source: string): string {
  const opener = checkOpener(source);
  return typeof opener === 'object' ? settledBody(source, opener) : source;
}

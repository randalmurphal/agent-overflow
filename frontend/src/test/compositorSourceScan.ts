import ts from 'typescript';

export interface CompositorSourceFinding {
  readonly kind: string;
  readonly line: number;
  readonly source: string;
}

interface FindingPattern {
  readonly kind: string;
  readonly expression: RegExp;
  readonly ignore?: (match: RegExpExecArray) => boolean;
}

const EMPTY_OR_NONE_CSS_VALUE = /^(?:''|""|``|'none'|"none"|`none`)$/;

/**
 * Kinds that can give an element its own backing store or offscreen pass in
 * WebKit and Blink wherever they appear. architecture.test.ts pins their
 * sites app-wide; the other kinds are pinned inside the scroll tree.
 */
export const GPU_SURFACE_KINDS: ReadonlySet<string> = new Set([
  'backdrop filter',
  '3D transform function',
  'mask image',
  'scroll-driven animation',
  'filter',
  'sticky position',
]);

const FINDING_PATTERNS: readonly FindingPattern[] = [
  {
    kind: 'will-change declaration',
    expression: /\bwill-change\s*:/g,
  },
  {
    kind: 'will-change utility',
    expression: /\bwill-change-(?:\[[^\]]+\]|[a-z0-9_-]+)/gi,
  },
  {
    kind: 'willChange property assignment',
    expression: /\.style\.willChange\s*=\s*([^;\n]+)/g,
    ignore: (match) => EMPTY_OR_NONE_CSS_VALUE.test(match[1].trim()),
  },
  {
    // A style object: `Object.assign(el.style, { willChange: ... })`.
    kind: 'willChange object property',
    expression: /(?:^|[{,])\s*willChange\s*:\s*([^,}\n]+)/gm,
    ignore: (match) => EMPTY_OR_NONE_CSS_VALUE.test(match[1].trim()),
  },
  {
    kind: 'will-change setProperty',
    expression: /\.setProperty\(\s*(['"])will-change\1\s*,\s*([^,)\n]+)/g,
    ignore: (match) => EMPTY_OR_NONE_CSS_VALUE.test(match[2].trim()),
  },
  {
    kind: 'Svelte transform style directive',
    expression: /style:(?:transform|translate|rotate|scale)(?![-\w])/g,
  },
  {
    kind: 'DOM transform property assignment',
    expression: /\.style\.(?:transform|translate|rotate|scale)\s*=\s*([^;\n]+)/g,
    ignore: (match) => EMPTY_OR_NONE_CSS_VALUE.test(match[1].trim()),
  },
  {
    kind: 'transform setProperty',
    expression: /\.setProperty\(\s*(['"])(?:transform|translate|rotate|scale)\1\s*,\s*([^,)\n]+)/g,
    ignore: (match) => EMPTY_OR_NONE_CSS_VALUE.test(match[2].trim()),
  },
  {
    // Covers CSS declarations, inline style strings, and Web Animations
    // keyframes while excluding parameter annotations such as
    // `transform: string` and properties such as `transform-origin`.
    kind: 'transform declaration or keyframe',
    expression: /(?:^|[{[,;])\s*(?:transform|translate|rotate|scale)(?![-\w])\s*:/gm,
  },
  {
    kind: 'Tailwind transform utility',
    expression:
      /(?<![\w-])(?:-?translate-[xyz]-(?:\[[^\]]+\]|[a-z0-9_./-]+)|-?rotate-(?:\[[^\]]+\]|[xyz]-[a-z0-9_./-]+|[0-9][a-z0-9_./-]*)|scale-(?:\[[^\]]+\]|[xyz]-[a-z0-9_./-]+|[0-9][a-z0-9_./-]*)|transform-(?:gpu|cpu|none))(?![\w-])/gi,
  },
  {
    kind: 'continuous spin animation',
    expression: /(?<![\w-])animate-spin(?![\w-])/g,
  },
  {
    kind: 'backdrop filter',
    expression: /(?<![\w-])(?:(?:-webkit-)?backdrop-filter\s*:|(?:webkitB|b)ackdropFilter\s*[:=]|backdrop-(?:blur|brightness|contrast|grayscale|hue-rotate|invert|opacity|saturate|sepia)(?:-(?:\[[^\]]+\]|[a-z0-9_./-]+))?(?![\w-]))/g,
  },
  {
    kind: '3D transform function',
    expression: /(?<![\w-])(?:translateZ|translate3d|scale3d|rotate3d|matrix3d|perspective)\(/g,
  },
  {
    // `mask` shorthand only with an image value: TS object keys named
    // `mask` are common and are not CSS.
    kind: 'mask image',
    expression: /\.setProperty\(\s*(['"])(?:-webkit-)?mask(?:-image)?\1|(?<![\w-])(?:(?:-webkit-)?mask-image\s*:|-webkit-mask\s*:|(?:webkitM|m)askImage\s*[:=]|mask\s*:\s*(?:url|(?:repeating-)?(?:linear|radial|conic)-gradient|image)\()/g,
  },
  {
    kind: 'scroll-driven animation',
    expression: /(?<![\w-])(?:(?:animation|scroll|view)-timeline(?:-name|-axis)?\s*:|(?:animation|scroll|view)Timeline\s*[:=])|(?<![\w$])(?:Scroll|View)Timeline\s*\(/g,
  },
  {
    // A function value distinguishes a CSS filter from TS `filter:` keys.
    kind: 'filter',
    expression: /(?<![\w-])(?:(?:-webkit-)?filter\s*:\s*(?:blur|brightness|contrast|drop-shadow|grayscale|hue-rotate|invert|opacity|saturate|sepia|url)\(|(?:blur|drop-shadow)-(?:none|xs|sm|md|lg|xl|2xl|3xl|\[[^\]]+\])(?![\w-])|drop-shadow(?![\w-]))/g,
  },
  {
    // The utility token is matched where class lists put it: between
    // whitespace, quotes, braces or a `class:` directive.
    kind: 'sticky position',
    expression: /(?:position\s*:\s*sticky\b|(?<=[\s"'`{:])sticky(?=[\s"'`}=])(?!\s*=\s*[^{]))/g,
  },
];

/** Tokens after which `/` divides an operand rather than opening a regex. */
const ENDS_OPERAND: ReadonlySet<ts.SyntaxKind> = new Set([
  ts.SyntaxKind.Identifier,
  ts.SyntaxKind.PrivateIdentifier,
  ts.SyntaxKind.NumericLiteral,
  ts.SyntaxKind.BigIntLiteral,
  ts.SyntaxKind.StringLiteral,
  ts.SyntaxKind.RegularExpressionLiteral,
  ts.SyntaxKind.NoSubstitutionTemplateLiteral,
  ts.SyntaxKind.TemplateTail,
  ts.SyntaxKind.CloseParenToken,
  ts.SyntaxKind.CloseBracketToken,
  ts.SyntaxKind.CloseBraceToken,
  ts.SyntaxKind.PlusPlusToken,
  ts.SyntaxKind.MinusMinusToken,
  ts.SyntaxKind.ThisKeyword,
  ts.SyntaxKind.SuperKeyword,
  ts.SyntaxKind.TrueKeyword,
  ts.SyntaxKind.FalseKeyword,
  ts.SyntaxKind.NullKeyword,
]);

/**
 * Blank comments without changing source offsets. The TypeScript scanner
 * understands strings, templates, and regular-expression literals, so a URL
 * or a `//` inside authored content is retained. HTML comments are removed
 * first because Svelte markup sits outside the TypeScript grammar.
 */
function withoutComments(source: string): string {
  const chars = [...source];
  const blank = (start: number, end: number): void => {
    for (let i = start; i < end; i += 1) {
      if (chars[i] !== '\n' && chars[i] !== '\r') chars[i] = ' ';
    }
  };

  for (const match of source.matchAll(/<!--[\s\S]*?-->/g)) {
    blank(match.index, match.index + match[0].length);
  }

  const htmlStripped = chars.join('');
  const scanner = ts.createScanner(
    ts.ScriptTarget.Latest,
    false,
    ts.LanguageVariant.Standard,
    htmlStripped,
  );
  // The brace depth at each open template substitution: the `}` that closes
  // one resumes the template, which the scanner reads only when asked to.
  const substitutions: number[] = [];
  let depth = 0;
  // The scanner reads `/` as division unless told a regular expression can
  // start here; a backtick or quote inside an unread regex literal would
  // otherwise open a template or string and hide the comments after it.
  let previous: ts.SyntaxKind = ts.SyntaxKind.Unknown;
  for (let token = scanner.scan(); token !== ts.SyntaxKind.EndOfFileToken; token = scanner.scan()) {
    // A `/` after `<` closes a Svelte or HTML tag (`</div>`), never a regex.
    if (
      (token === ts.SyntaxKind.SlashToken || token === ts.SyntaxKind.SlashEqualsToken)
      && !ENDS_OPERAND.has(previous)
      && previous !== ts.SyntaxKind.LessThanToken
    ) {
      token = scanner.reScanSlashToken();
    }
    if (token !== ts.SyntaxKind.SingleLineCommentTrivia && token !== ts.SyntaxKind.MultiLineCommentTrivia) {
      previous = token;
    }
    if (token === ts.SyntaxKind.TemplateHead) {
      substitutions.push(depth);
    } else if (token === ts.SyntaxKind.OpenBraceToken) {
      depth += 1;
    } else if (token === ts.SyntaxKind.CloseBraceToken) {
      if (substitutions.at(-1) === depth) {
        if (scanner.reScanTemplateToken(false) === ts.SyntaxKind.TemplateTail) substitutions.pop();
      } else {
        depth -= 1;
      }
    } else if (
      token === ts.SyntaxKind.SingleLineCommentTrivia
      || token === ts.SyntaxKind.MultiLineCommentTrivia
    ) {
      blank(scanner.getTokenPos(), scanner.getTextPos());
    }
  }
  return chars.join('');
}

function lineNumberAt(source: string, offset: number): number {
  let line = 1;
  for (let i = 0; i < offset; i += 1) {
    if (source.charCodeAt(i) === 10) line += 1;
  }
  return line;
}

/** Finds authored properties that can create or animate a compositor node. */
export function findCompositorSourceFindings(source: string): CompositorSourceFinding[] {
  const searchable = withoutComments(source);
  const findings: CompositorSourceFinding[] = [];
  for (const pattern of FINDING_PATTERNS) {
    pattern.expression.lastIndex = 0;
    for (let match = pattern.expression.exec(searchable); match; match = pattern.expression.exec(searchable)) {
      if (pattern.ignore?.(match)) continue;
      const line = lineNumberAt(source, match.index);
      findings.push({
        kind: pattern.kind,
        line,
        source: source.split(/\r?\n/, line)[line - 1].trim().replace(/\s+/g, ' '),
      });
    }
  }
  return findings.sort((a, b) => a.line - b.line || a.kind.localeCompare(b.kind));
}

const INLINE_MASK_IMAGE_PATTERNS: readonly FindingPattern[] = [
  {
    kind: 'Svelte mask style directive',
    expression: /style:(?:-webkit-)?mask(?:-image)?(?![-\w])/g,
  },
  {
    kind: 'DOM mask style property assignment',
    expression: /\.style\.(?:webkitM|m)ask(?:Image)?\s*=/g,
  },
  {
    kind: 'DOM mask setProperty',
    expression: /\.setProperty\(\s*(['"])(?:-webkit-)?mask(?:-image)?\1/g,
  },
  {
    kind: 'inline style attribute mask-image',
    expression: /\bstyle\s*=\s*(?:"[^"]*"|'[^']*'|\{[^}]*\})/g,
    ignore: (match) => !/(?:-webkit-)?mask-image\s*:/i.test(match[0]),
  },
  {
    kind: 'HTML builder inline style mask-image',
    expression: /\battribute\(\s*['"]style['"][^)]*\)/g,
    ignore: (match) => !/(?:-webkit-)?mask-image\s*:/i.test(match[0]),
  },
  {
    kind: 'inline mask-image url() declaration outside stylesheet rule',
    expression: /(?<![\w-])(?:-webkit-)?mask-image\s*:\s*(?:url\(\s*["']?#|(?:\$\{|\{))/g,
  },
];

const CSS_CLASS_RULE_ON_LINE = /\.[a-zA-Z0-9_${}-]+\s*\{[^}]*(?:-webkit-)?mask-image\s*:/;

/**
 * Finds inline `mask-image` writes (style attributes, `style:` directives,
 * `.style.maskImage`, `.style.setProperty`, or inline style builders).
 *
 * Inline `mask-image: url(#...)` bypasses WebKit's inlineStyleCache and
 * retains un-evicted Style::CachedImage / MatchedDeclarationsCache entries
 * on every mount; sprite masks must come from a shared stylesheet class.
 */
export function findInlineMaskImageFindings(source: string): CompositorSourceFinding[] {
  // Strip `<style>...</style>` blocks from Svelte components so stylesheet
  // rules (e.g. gradient fades) are not scanned as inline style writes.
  const withoutStyleBlocks = source.replace(/<style\b[^>]*>[\s\S]*?<\/style>/g, (block) =>
    block.replace(/[^\r\n]/g, ' '),
  );
  const searchable = withoutComments(withoutStyleBlocks);
  const lines = source.split(/\r?\n/);
  const findings: CompositorSourceFinding[] = [];
  for (const pattern of INLINE_MASK_IMAGE_PATTERNS) {
    pattern.expression.lastIndex = 0;
    for (let match = pattern.expression.exec(searchable); match; match = pattern.expression.exec(searchable)) {
      if (pattern.ignore?.(match)) continue;
      const line = lineNumberAt(source, match.index);
      const rawLine = lines[line - 1] ?? '';
      if (
        pattern.kind === 'inline mask-image url() declaration outside stylesheet rule'
        && CSS_CLASS_RULE_ON_LINE.test(rawLine)
      ) {
        continue;
      }
      findings.push({
        kind: pattern.kind,
        line,
        source: rawLine.trim().replace(/\s+/g, ' '),
      });
    }
  }
  return findings.sort((a, b) => a.line - b.line || a.kind.localeCompare(b.kind));
}

function blankMatches(source: string, pattern: RegExp): string {
  return source.replace(pattern, (block) => block.replace(/[^\r\n]/g, ' '));
}

function normalizedLine(lines: readonly string[], line: number): string {
  return (lines[line - 1] ?? '').trim().replace(/\s+/g, ' ');
}

/**
 * Scan a TypeScript/JavaScript slice for direct `.animate(` (or `?.animate(` /
 * `.animate?.(`) calls using the TypeScript scanner so comments, strings,
 * regexes, and template text are ignored while `${...}` expressions are scanned.
 */
function scanTsSliceForDirectAnimateCalls(
  code: string,
  baseOffset: number,
  fullSource: string,
  lines: readonly string[],
  findings: CompositorSourceFinding[],
): void {
  const scanner = ts.createScanner(
    ts.ScriptTarget.Latest,
    true,
    ts.LanguageVariant.Standard,
    code,
  );
  const substitutions: number[] = [];
  let depth = 0;
  let previous: ts.SyntaxKind = ts.SyntaxKind.Unknown;
  let animateOffset: number | null = null;
  let afterAnimateDot = false;

  for (let token = scanner.scan(); token !== ts.SyntaxKind.EndOfFileToken; token = scanner.scan()) {
    if (
      (token === ts.SyntaxKind.SlashToken || token === ts.SyntaxKind.SlashEqualsToken)
      && !ENDS_OPERAND.has(previous)
    ) {
      token = scanner.reScanSlashToken();
    }

    if (animateOffset !== null) {
      if (token === ts.SyntaxKind.OpenParenToken) {
        const line = lineNumberAt(fullSource, animateOffset);
        findings.push({
          kind: 'direct .animate() call',
          line,
          source: normalizedLine(lines, line),
        });
        animateOffset = null;
        afterAnimateDot = false;
      } else if (!afterAnimateDot && token === ts.SyntaxKind.QuestionDotToken) {
        afterAnimateDot = true;
      } else {
        animateOffset = null;
        afterAnimateDot = false;
      }
    }

    if (
      (previous === ts.SyntaxKind.DotToken || previous === ts.SyntaxKind.QuestionDotToken)
      && token === ts.SyntaxKind.Identifier
      && scanner.getTokenValue() === 'animate'
    ) {
      animateOffset = baseOffset + scanner.getTokenStart();
      afterAnimateDot = false;
    }

    previous = token;
    if (token === ts.SyntaxKind.TemplateHead) {
      substitutions.push(depth);
    } else if (token === ts.SyntaxKind.OpenBraceToken) {
      depth += 1;
    } else if (token === ts.SyntaxKind.CloseBraceToken) {
      if (substitutions.at(-1) === depth) {
        if (scanner.reScanTemplateToken(false) === ts.SyntaxKind.TemplateTail) substitutions.pop();
      } else {
        depth -= 1;
      }
    }
  }
}

/**
 * Advance from an opening `{` at `openIndex` in Svelte markup to the matching
 * `}`, skipping quoted strings, template literals, and JS comments inside.
 */
function findMatchingBrace(source: string, openIndex: number): number {
  let depth = 1;
  let i = openIndex + 1;
  while (i < source.length && depth > 0) {
    const ch = source[i];
    if (ch === '\'' || ch === '"') {
      const quote = ch;
      i += 1;
      while (i < source.length) {
        if (source[i] === '\\') {
          i += 2;
          continue;
        }
        if (source[i] === quote) {
          i += 1;
          break;
        }
        i += 1;
      }
      continue;
    }
    if (ch === '`') {
      i += 1;
      while (i < source.length) {
        if (source[i] === '\\') {
          i += 2;
          continue;
        }
        if (source[i] === '$' && source[i + 1] === '{') {
          const endExpr = findMatchingBrace(source, i + 1);
          i = endExpr + 1;
          continue;
        }
        if (source[i] === '`') {
          i += 1;
          break;
        }
        i += 1;
      }
      continue;
    }
    if (ch === '/' && source[i + 1] === '/') {
      const nl = source.indexOf('\n', i + 2);
      i = nl === -1 ? source.length : nl + 1;
      continue;
    }
    if (ch === '/' && source[i + 1] === '*') {
      const end = source.indexOf('*/', i + 2);
      i = end === -1 ? source.length : end + 2;
      continue;
    }
    if (ch === '{') depth += 1;
    else if (ch === '}') depth -= 1;
    if (depth === 0) return i;
    i += 1;
  }
  return source.length - 1;
}

/**
 * Finds direct Web Animations `.animate(...)` calls in TypeScript or Svelte
 * source, ignoring comments, string/template/regex literals, HTML text, and
 * `<style>` blocks.
 */
export function findDirectAnimateCalls(
  source: string,
  options: { svelte?: boolean } = {},
): CompositorSourceFinding[] {
  if (!source.includes('animate')) return [];
  const lines = source.split(/\r?\n/);
  const findings: CompositorSourceFinding[] = [];

  if (!options.svelte) {
    scanTsSliceForDirectAnimateCalls(source, 0, source, lines, findings);
    return findings.sort((a, b) => a.line - b.line || a.kind.localeCompare(b.kind));
  }

  let stripped = blankMatches(source, /<!--[\s\S]*?-->/g);
  stripped = blankMatches(stripped, /<style\b[^>]*>[\s\S]*?<\/style>/gi);

  // Scan every `<script>` block as TypeScript.
  for (const match of stripped.matchAll(/<script\b[^>]*>([\s\S]*?)<\/script>/gi)) {
    const openTagEnd = match[0].indexOf('>') + 1;
    const bodyStart = match.index + openTagEnd;
    scanTsSliceForDirectAnimateCalls(match[1], bodyStart, source, lines, findings);
  }

  // Scan every `{...}` mustache expression in the remaining markup.
  const markup = blankMatches(stripped, /<script\b[^>]*>[\s\S]*?<\/script>/gi);
  for (let i = 0; i < markup.length; i += 1) {
    if (markup[i] !== '{') continue;
    const close = findMatchingBrace(markup, i);
    scanTsSliceForDirectAnimateCalls(markup.slice(i + 1, close), i + 1, source, lines, findings);
    i = close;
  }

  return findings.sort((a, b) => a.line - b.line || a.kind.localeCompare(b.kind));
}

const INLINE_CUSTOM_PROP_DECL = /(?:^|[;\s{"'`])(--[a-zA-Z0-9_-]+)\s*:/g;
const SVELTE_CUSTOM_PROP_DIRECTIVE = /(?:^|(?<=[\s<]))style:--[a-zA-Z0-9_-]+(?:\|[a-zA-Z0-9_-]+)*(?=\s*(?:=|[\s/>]))/g;
const SET_CUSTOM_PROP_CALL = /\.setProperty\(\s*['"`]--[a-zA-Z0-9_-]+/g;
const INLINE_STYLE_ATTR_START = /(?<![\w:-])style\s*=\s*/g;

/**
 * Finds inline CSS custom-property (`--*`) writes on elements:
 * - Svelte `style:--name` directives
 * - inline `style="...--name:..."` or `style={...--name:...}` attributes
 * - imperative `.setProperty('--name', ...)` calls
 *
 * Ignores comments, `<style>` blocks, and reads such as `var(--name)`.
 */
export function findInlineCustomPropertyFindings(source: string): CompositorSourceFinding[] {
  if (!source.includes('--')) return [];
  const withoutStyleBlocks = blankMatches(source, /<style\b[^>]*>[\s\S]*?<\/style>/gi);
  const searchable = withoutComments(withoutStyleBlocks);
  const lines = source.split(/\r?\n/);
  const findings: CompositorSourceFinding[] = [];

  for (const match of searchable.matchAll(SVELTE_CUSTOM_PROP_DIRECTIVE)) {
    const line = lineNumberAt(source, match.index);
    findings.push({
      kind: 'Svelte custom-property style directive',
      line,
      source: normalizedLine(lines, line),
    });
  }

  for (const match of searchable.matchAll(SET_CUSTOM_PROP_CALL)) {
    const line = lineNumberAt(source, match.index);
    findings.push({
      kind: 'DOM custom-property setProperty',
      line,
      source: normalizedLine(lines, line),
    });
  }

  for (const match of searchable.matchAll(INLINE_STYLE_ATTR_START)) {
    const valueStart = match.index + match[0].length;
    const opener = searchable[valueStart];
    let valueEnd = valueStart;
    if (opener === '"' || opener === '\'') {
      let i = valueStart + 1;
      while (i < searchable.length) {
        if (searchable[i] === '{') {
          i = findMatchingBrace(searchable, i) + 1;
          continue;
        }
        if (searchable[i] === opener) {
          valueEnd = i + 1;
          break;
        }
        i += 1;
      }
    } else if (opener === '{') {
      valueEnd = findMatchingBrace(searchable, valueStart) + 1;
    } else {
      continue;
    }

    const attrValue = searchable.slice(valueStart, valueEnd);
    for (const decl of attrValue.matchAll(INLINE_CUSTOM_PROP_DECL)) {
      const offset = valueStart + decl.index + decl[0].indexOf(decl[1]);
      const line = lineNumberAt(source, offset);
      findings.push({
        kind: 'inline style attribute custom property',
        line,
        source: normalizedLine(lines, line),
      });
    }
  }

  return findings.sort((a, b) => a.line - b.line || a.kind.localeCompare(b.kind));
}

const SVELTE_STYLE_DIRECTIVE = /(?:^|(?<=[\s<]))style:(?:--)?[a-zA-Z_-][a-zA-Z0-9_-]*(?:\|[a-zA-Z0-9_-]+)*(?=\s*(?:=|[\s/>]))/g;

/**
 * Finds Svelte `style:<prop>` directives in component markup, ignoring
 * `<script>`, `<style>`, and HTML comments.
 */
export function findStyleDirectiveFindings(source: string): CompositorSourceFinding[] {
  if (!source.includes('style:')) return [];
  let markup = blankMatches(source, /<!--[\s\S]*?-->/g);
  markup = blankMatches(markup, /<script\b[^>]*>[\s\S]*?<\/script>/gi);
  markup = blankMatches(markup, /<style\b[^>]*>[\s\S]*?<\/style>/gi);
  const lines = source.split(/\r?\n/);
  const findings: CompositorSourceFinding[] = [];

  for (const match of markup.matchAll(SVELTE_STYLE_DIRECTIVE)) {
    const line = lineNumberAt(source, match.index);
    findings.push({
      kind: 'Svelte style directive',
      line,
      source: normalizedLine(lines, line),
    });
  }

  return findings.sort((a, b) => a.line - b.line || a.kind.localeCompare(b.kind));
}

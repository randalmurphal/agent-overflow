// The two characters that stand for a project with no icon of its own.
//
// A name splits into words at `-`, `_`, `.`, `/`, whitespace and camelCase
// humps. Two words give the first character of each, three or more the
// first character of the first and the last (siblings such as acme-app-web
// and acme-app-api differ at the end), and one word its first two
// characters. A character is a grapheme, so an accent, a surrogate pair or
// a joined emoji is never cut.

const graphemes = new Intl.Segmenter(undefined, { granularity: 'grapheme' });

function characters(text: string): string[] {
  return Array.from(graphemes.segment(text), (part) => part.segment);
}

function words(name: string): string[] {
  return name
    .replace(/([\p{Ll}\p{N}])(\p{Lu})/gu, '$1 $2')
    .replace(/(\p{Lu})(\p{Lu}\p{Ll})/gu, '$1 $2')
    .split(/[-_./\s]+/u)
    // A scope or a bracket (`@acme/web`, `(old) web`) is not an initial.
    .map((word) => word.replace(/^\p{P}+/u, ''))
    .filter((word) => word !== '');
}

/** Uppercased one character at a time, because `ß` uppercases to two. */
function initial(character: string): string {
  return characters(character.toUpperCase())[0] ?? '';
}

export function projectMonogram(name: string, prefix = ''): string {
  const parts = words(name);
  const prefixParts = prefix ? words(prefix) : [];
  if (prefixParts.length > 0 && parts.length > 0) {
    return [characters(prefixParts[0])[0], characters(parts[0])[0]].map(initial).join('');
  }
  if (parts.length === 0) return characters(name.trim()).slice(0, 2).join('') || '?';
  const picked = parts.length === 1
    ? characters(parts[0]).slice(0, 2)
    : [characters(parts[0])[0], characters(parts[parts.length - 1])[0]];
  return picked.map(initial).join('');
}

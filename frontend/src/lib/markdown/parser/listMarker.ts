// The splitter, block cache and tokenizer must agree on complete and
// partial markers. The Roman groups are individually optional, but a
// marker always needs at least one letter before its punctuation.
export const romanUpper = '(?=[A-Z])(?:C|XC|L?X{0,3}(?:IX|IV|V?I{0,3}))';
export const romanLower = romanUpper.toLowerCase();
const orderedMarker = `(?:\\d{1,9}|[a-zA-Z]|${romanUpper}|${romanLower})`;
export const bulletPattern = `(?:[*+-]|${orderedMarker}[.)])`;
const PARTIAL_MARKER = new RegExp(`^[ \\t]*(?:[*+-]|${orderedMarker}[.)]?)$`);
const LIST_ITEM_LINE = new RegExp(`^ {0,3}${bulletPattern}[ \\t]`);

/** An unfinished line can still acquire the punctuation or space of a marker.
 * Both the message splitter and the block cache have to keep its list open. */
export function isPartialListMarker(line: string): boolean {
    return PARTIAL_MARKER.test(line);
}

// A marker with its following space fits in the first 14 characters.
// Avoid inspecting a growing list past that point.
export function startsWithListItem(source: string): boolean {
    return LIST_ITEM_LINE.test(source.length > 14 ? source.slice(0, 14) : source);
}

// Most block probes are prose. Reject them before running the grammar,
// reading at most the three-space indent and a nine-character marker.
export function listMarkerMayStart(source: string): boolean {
    let index = 0;
    while (index < 4 && source.charCodeAt(index) === 32) index++;
    if (index > 3) return false;
    const marker = source.charCodeAt(index);
    if (marker === 42 || marker === 43 || marker === 45) {
        const next = source.charCodeAt(index + 1);
        return index + 1 === source.length || next === 9 || next === 10 || next === 32;
    }
    const limit = index + 9;
    for (; index < limit; index++) {
        const c = source.charCodeAt(index);
        if (!((c >= 48 && c <= 57) || (c >= 65 && c <= 90) || (c >= 97 && c <= 122))) return false;
        const next = source.charCodeAt(index + 1);
        if (next === 41 || next === 46) return true;
    }
    return false;
}

/**
 * Cell boundaries and spans for GFM and extended tables. Both block rules
 * must agree on which pipes belong to a code span and which split a row.
 */
export interface TableCell {
  position: number;
  colspan: number;
  rowspan: number;
  text: string;
}

// Only constructing subsequent rows needs the target. Do not retain the
// working rows or their targets in the inline token tree.
interface WorkingCell extends TableCell {
  rowSpanTarget?: TableCell;
}
type WorkingRow = WorkingCell[];

/** The start of the last backtick run of each length in `src`. */
function lastBacktickRuns(src: string): Map<number, number> {
  const last = new Map<number, number>();
  for (let i = src.indexOf('`'); i !== -1; i = src.indexOf('`', i)) {
    let run = 1;
    while (src[i + run] === '`')
      run++;
    last.set(run, i);
    i += run;
  }
  return last;
}

export function tableWidth(row: TableCell[]): number {
  const last = row.at(-1);
  return last ? last.position + last.colspan : 0;
}

// Only matching backtick runs protect a pipe. A lone backtick is literal.
export function splitCells(source: string, count: number | null): WorkingRow {
  const cells: WorkingRow = [];
  let start = 0;
  let position = 0;
  let fence = 0;
  let runs: Map<number, number> | undefined;
  for (let i = 0; i <= source.length; i++) {
    const ch = source[i];
    if (ch === '\\' && i + 1 < source.length) {
      i++;
      continue;
    }
    if (ch === '`') {
      let run = 1;
      while (source[i + run] === '`') run++;
      if (fence === 0) {
        runs ??= lastBacktickRuns(source);
        if ((runs.get(run) ?? -1) > i) fence = run;
      } else if (fence === run) {
        fence = 0;
      }
      i += run - 1;
      continue;
    }
    if (i < source.length && (ch !== '|' || fence)) continue;

    const text = source.slice(start, i).trim();
    // The outer pipe opens the row. In "|| value |" the next pipe
    // closes an empty cell and must not extend it into the value column.
    if (!text && start === 0) {
      start = i + 1;
      continue;
    }
    if (!text && i === source.length) break;
    let colspan = 1;
    while (source[i + colspan] === '|') colspan++;
    cells.push({ position, rowspan: 1, colspan, text: text.replace(/\\\|/g, '|') });
    position += colspan;
    i += colspan - 1;
    start = i + 1;
  }

  if (count === null) return cells;
  while (cells.length && cells[cells.length - 1].position >= count) cells.pop();
  if (position > count && cells.length) {
    const last = cells[cells.length - 1];
    last.colspan = count - last.position;
  }
  while (position < count) cells.push({ position: position++, colspan: 1, rowspan: 1, text: '' });
  return cells;
}

// A superscript or an escaped caret belongs to the inline text.
function continuesCell(text: string): boolean {
  if (!text.endsWith('^') || /\^[^^\n\r]+\^$/.test(text)) return false;
  let escapes = 0;
  for (let i = text.length - 2; text[i] === '\\'; i--) escapes++;
  return escapes % 2 === 0;
}

// Rows are ordered by column. A caret extends the first overlapping cell
// above it, through any earlier continuation.
function joinRowSpans(cells: WorkingRow, previous: WorkingRow): void {
  let cursor = 0;
  let extended: TableCell | undefined;
  for (const cell of cells) {
    if (!continuesCell(cell.text)) continue;
    const value = cell.text.slice(0, -1).trim();
    cell.text = /^\^*$/.test(value) ? '' : value;
    while (cursor < previous.length && previous[cursor].position + previous[cursor].colspan <= cell.position) cursor++;
    for (let i = cursor; i < previous.length; i++) {
      const above = previous[i];
      if (above.position >= cell.position + cell.colspan) break;
      // Two multi-column cells may only join over the same columns.
      if (cell.colspan > 1 && above.colspan > 1 &&
          (cell.position !== above.position || cell.colspan !== above.colspan)) continue;
      const target = above.rowSpanTarget ?? above;
      cell.rowSpanTarget = target;
      if (cell.text && !target.text.includes(cell.text)) {
        target.text += (target.text ? ' ' : '') + cell.text;
      }
      // Several adjacent carets can point to one wide cell in this row.
      if (target !== extended) target.rowspan++;
      extended = target;
      cell.rowspan = 0;
      break;
    }
  }
}

// A row span cannot cross the boundary of a thead, tbody or tfoot.
export function splitTableRows(rows: string[], colCount: number): WorkingRow[] {
  const processed: WorkingRow[] = [];
  for (const source of rows) {
    const row = splitCells(source, colCount);
    const previous = processed[processed.length - 1];
    if (previous?.length) joinRowSpans(row, previous);
    processed.push(row);
  }
  return processed;
}

import type { Lexer } from './Lexer';
import type { Token } from './tokens';
import { other } from './rules';
import { splitCells, splitTableRows, type TableCell } from './tableCells';

/** Per-column alignment as the delimiter row declares it. */
export type TableAlignment = 'left' | 'center' | 'right' | null;

type Cell<Tag extends 'th' | 'td'> = TableCell & { type: Tag; tokens: Token[]; align: TableAlignment };
type Row<Tag extends 'th' | 'td'> = { type: 'tr'; tokens: Cell<Tag>[] };
export type TH = Cell<'th'>;
export type TD = Cell<'td'>;
export type THeadRow = Row<'th'>;
export type TRow = Row<'td'>;
export interface THead {
  type: 'thead';
  tokens: THeadRow[];
}
export interface TBody {
  type: 'tbody';
  tokens: TRow[];
}
export interface TFoot {
  type: 'tfoot';
  tokens: TRow[];
}
/** A table's caption, first among its sections (jsonTable.ts builds one). */
export interface TCaption {
  type: 'caption';
  tokens: Token[];
}
export type TableSection = TCaption | THead | TBody | TFoot;
export interface TableToken {
  type: 'table';
  tokens: TableSection[];
  raw: string;
  align: TableAlignment[];
}

const tableCellRuns = new WeakSet<Token[]>();
/** Whether an inline tokenizer is reading a whole table cell. */
export const isTableCellRun = (tokens: Token[]): boolean => tableCellRuns.has(tokens);

export function tableRowTokens<Tag extends 'th' | 'td'>(
  rows: TableCell[][],
  alignment: TableAlignment[],
  lexer: Lexer,
  type: Tag,
  eager = false,
): Row<Tag>[] {
  const result: Row<Tag>[] = [];
  for (const row of rows) {
    const cells: Cell<Tag>[] = [];
    for (const cell of row) {
      const run: Token[] = [];
      tableCellRuns.add(run);
      cells.push({
        type,
        rowspan: cell.rowspan,
        colspan: cell.colspan,
        text: cell.text,
        position: cell.position,
        tokens: eager ? lexer.inlineTokens(cell.text, run) : lexer.inline(cell.text, run),
        align: alignment[cell.position],
      });
    }
    result.push({ type: 'tr', tokens: cells });
  }
  return result;
}

export function tableAlignment(cells: string[]): TableAlignment[] {
  return cells.map(cell => {
    if (other.tableAlignRight.test(cell)) return 'right';
    if (other.tableAlignCenter.test(cell)) return 'center';
    if (other.tableAlignLeft.test(cell)) return 'left';
    return null;
  });
}

/** A block can switch between the GFM and extended rules as it grows.
 * Both rules publish the same token tree to the live and static renderers. */
export function tableToken(
  lexer: Lexer,
  raw: string,
  align: TableAlignment[],
  headers: TableCell[][],
  bodyRows: string[],
  footerRow?: string,
): TableToken {
  const tokens: TableSection[] = [];
  if (headers.length) {
    tokens.push({ type: 'thead', tokens: tableRowTokens(headers, align, lexer, 'th') });
  }
  if (bodyRows.length) {
    const rows = splitTableRows(bodyRows, align.length);
    tokens.push({ type: 'tbody', tokens: tableRowTokens(rows, align, lexer, 'td') });
  }
  if (footerRow !== undefined) {
    const footer = splitCells(footerRow, align.length);
    tokens.push({ type: 'tfoot', tokens: tableRowTokens([footer], align, lexer, 'td') });
  }
  return { type: 'table', tokens, raw, align };
}

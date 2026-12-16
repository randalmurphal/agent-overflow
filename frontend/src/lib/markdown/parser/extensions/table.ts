import type { Extension } from '../index';
import type { Lexer } from '../engine';
import { tableToken, tableRowTokens, type TableAlignment, type TRow } from '../engine/table';
import { splitTableRows } from '../engine/tableCells';
import { parseTableSource, tableStart } from './tableSource';

// Cells are trimmed before a final caret can extend the preceding row.
// Use the same whitespace range as trim(), including nonbreaking spaces.
// A superscript or an escaped pipe here only causes a full parse.
export const maySpanPreviousRow = (row: string): boolean => /\^\s*(?:\||$)/m.test(row);
export const tokenizeTableTail = (
    src: string,
    lexer: Lexer
): { raw: string; align: TableAlignment[]; headerRowCount: number; rows: TRow[] } | null => {
    const table = parseTableSource(src);
    if (!table || table.raw !== src || table.footerRow !== undefined || table.headerRows.length === 0 || table.bodyRows.length === 0)
        return null;
    for (const row of table.bodyRows) {
        if (maySpanPreviousRow(row))
            return null;
    }
    const rows = splitTableRows(table.bodyRows, table.alignment.length);
    return {
        raw: table.raw,
        align: table.alignment,
        headerRowCount: table.headerRows.length,
        rows: tableRowTokens(rows, table.alignment, lexer, 'td', true)
    };
};
// Adds support for extended tables in marked with row spanning, column spanning,
// multi-row headers, and column alignment
export const markedTable: Extension = {
    name: 'table',
    level: 'block',
    start: tableStart,
    tokenizer(src) {
        const table = parseTableSource(src);
        if (!table)
            return undefined;
        const headers = splitTableRows(table.headerRows, table.alignment.length);
        return tableToken(this.lexer, table.raw, table.alignment, headers, table.bodyRows, table.footerRow);
    }
};

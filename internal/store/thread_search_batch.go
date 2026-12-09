package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// The batch statements read their rows from one JSON array each, so every
// batch length runs the same three cached statements on the writer
// (stmt_cache.go). Mapping rows insert in array order (ORDER BY key), so
// their rowids are allocated in the batch's order, as they were per row.
// The text insert names each rowid and needs no order.
const (
	indexSearchBatchRowsSQL = `INSERT INTO thread_search_rows(thread_id,item_id,source,kind)
 SELECT b.value ->> 0, b.value ->> 1, ?2, b.value ->> 2 FROM json_each(?1) b WHERE true ORDER BY b.key
 ON CONFLICT(thread_id,item_id,source) DO UPDATE SET kind=excluded.kind
 RETURNING rowid,thread_id,item_id`
	clearSearchBatchTextSQL = `DELETE FROM thread_search WHERE rowid IN (SELECT value FROM json_each(?))`
	writeSearchBatchTextSQL = `INSERT INTO thread_search(rowid,text)
 SELECT b.value ->> 0, b.value ->> 1 FROM json_each(?) b`
)

// indexSettledItemsTx applies the ordinary settle hook in bounded batches.
// Mapping rows retain their insertion order and identity, including on an
// upsert, so ranking ties and per-thread search semantics do not change.
func indexSettledItemsTx(tx *sql.Tx, items []Item, source string) error {
	for start := 0; start < len(items); start += 128 {
		batch := items[start:min(start+128, len(items))]
		keys := make([][3]string, 0, len(batch))
		texts := make(map[[2]string]string, len(batch))
		for _, item := range batch {
			kind, indexed := threadSearchItemKinds[item.Kind]
			if !indexed || !settledItemStatus(item.Status) {
				continue
			}
			keys = append(keys, [3]string{item.ThreadID, item.ID, kind})
			texts[[2]string{item.ThreadID, item.ID}] = item.Summary
		}
		if len(keys) == 0 {
			continue
		}
		encodedKeys, err := json.Marshal(keys)
		if err != nil {
			return fmt.Errorf("store: encode search batch rows: %w", err)
		}
		rows, err := tx.Query(indexSearchBatchRowsSQL, string(encodedKeys), source)
		if err != nil {
			return fmt.Errorf("store: index search batch: %w", err)
		}
		rowIDs := make([]int64, 0, len(keys))
		values := make([][2]any, 0, len(keys))
		for rows.Next() {
			var rowID int64
			var threadID, itemID string
			if err := rows.Scan(&rowID, &threadID, &itemID); err != nil {
				return errors.Join(fmt.Errorf("store: read search batch row: %w", err), rows.Close())
			}
			rowIDs = append(rowIDs, rowID)
			values = append(values, [2]any{rowID, texts[[2]string{threadID, itemID}]})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("store: read search batch: %w", err)
		}
		encodedRowIDs, err := json.Marshal(rowIDs)
		if err != nil {
			return fmt.Errorf("store: encode search batch rowids: %w", err)
		}
		encodedValues, err := json.Marshal(values)
		if err != nil {
			return fmt.Errorf("store: encode search batch text: %w", err)
		}
		// Even a newly allocated mapping can reuse an old rowid. Clear its
		// previous FTS text, as the single-row hook does, before inserting.
		if _, err := tx.Exec(clearSearchBatchTextSQL, string(encodedRowIDs)); err != nil {
			return fmt.Errorf("store: clear search batch text: %w", err)
		}
		if _, err := tx.Exec(writeSearchBatchTextSQL, string(encodedValues)); err != nil {
			return fmt.Errorf("store: write search batch text: %w", err)
		}
	}
	return nil
}

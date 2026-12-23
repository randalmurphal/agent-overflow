package store

// Posts turns. A posts turn is one whose model output reaches the person
// only through posts. items.posts says where a row stands (Item.Posts):
// PostsNone for an ordinary row, PostsTurn for a top-level row of a posts
// turn, PostsPost for a post. The model's prose and generated images of a
// posts turn (PostsTurn) fold into its activity run; only a post is the
// thread's output. The column is the only source of both facts: nothing
// reads meta to learn a row's kind. Imported history has no column and
// reads PostsNone.
//
// This file owns the store's reading of the rule, in SQL for the readers
// that select rows and in Go for the ones that filter loaded rows. The
// client's twin is frontend/src/lib/utils/postsRows.ts, and the shared
// activity-run vectors hold the membership half of both to each other.
const (
	PostsNone = 0
	PostsTurn = 1
	PostsPost = 2
)

// The posts value of the row an arm reads, as timelineSelection.Where and
// Columns write it: the arm renderer renders each as the arm row's
// items.posts on a local arm, own or inherited, and as PostsNone on an
// imported arm. armPosts reads the column from the arm's own row.
// armPostsByRowID probes the row by rowid instead, for a read whose arms
// walk a covering top-level index the column is not in: the walk stays on
// the index and reads the row only for a candidate the index already
// kept. It also reads a post Claude discarded as PostsTurn, so such a post
// is no answer. Every placeholder begins with armPostsPrefix (renderArmPosts).
const (
	armPostsPrefix  = "{arm_posts"
	armPosts        = armPostsPrefix + "}"
	armPostsByRowID = armPostsPrefix + "_by_rowid}"
)

// armPostsLocal and armPostsByRowIDLocal are the local renderings of the
// placeholders above.
var (
	armPostsLocal        = "items.posts"
	armPostsByRowIDLocal = "(SELECT CASE WHEN " + discardedPostSQL("output_probe") + " THEN 1 ELSE output_probe.posts END FROM items AS output_probe WHERE output_probe.rowid = items.rowid)"
)

// discardedPostSQL is whether row, an items alias, is a post of a response
// Claude discarded: one its response's abandonment record names
// (AbandonedBlocksRecordID, discarded_rows.go). The row stays a post on
// screen, where a read marks it (Item.DiscardedBy). Only a post reads the
// record, by its key.
func discardedPostSQL(row string) string {
	return `(` + row + `.posts = 2 AND json_valid(` + row + `.meta) AND EXISTS (
	  SELECT 1 FROM items AS discard_record, json_each(discard_record.meta, '$.item_ids') AS discard_named
	   WHERE discard_record.thread_id = ` + row + `.thread_id
	     AND discard_record.id = 'notification:' || ` + row + `.turn_index || ':abandoned:' || json_extract(` + row + `.meta, '$.` + metaKeyAPIMessageID + `')
	     AND discard_record.tool_name = '` + AbandonedBlocksNotificationKind + `'
	     AND discard_named.value = ` + row + `.id))`
}

// outputRowSQL is the main timeline's output predicate over posts, one of
// the placeholders above: an assistant_text row that is not a posts turn's
// folded row, nor a post Claude discarded (armPostsByRowIDLocal reads one as
// folded).
func outputRowSQL(posts string) string {
	return `items.kind = 'assistant_text' AND ` + posts + ` <> 1`
}

// IsOutputRow is outputRowSQL for a loaded top-level row, whose read marked
// it when Claude discarded it (Item.DiscardedBy).
func IsOutputRow(item Item) bool {
	discardedPost := item.Posts == PostsPost && item.DiscardedBy != ""
	return item.Kind == "assistant_text" && item.Posts != PostsTurn && !discardedPost
}

// postsScanSQL is a run scan row's posts state for a row whose posts
// value is posts: 0 for an ordinary row, 2 for a row that joins its run
// because it is a posts turn's model output (assistant_text at PostsTurn),
// and 1 for any other row of a posts turn. Meta is read only at PostsTurn:
// an async question card (a questions array) stays out of the run, as it
// does in any turn, and so does a generated image the app failed to import
// (a non-empty generatedImage.error), which must stay visible.
func postsScanSQL(posts string) string {
	return `CASE WHEN ` + posts + ` = 0 THEN 0
      WHEN ` + posts + ` = 1 AND items.kind = 'assistant_text' AND json_valid(items.meta)
       AND json_type(items.meta, '$.questions') IS NOT 'array'
       AND NOT (json_type(items.meta, '$.generatedImage.error') IS 'text'
                AND json_extract(items.meta, '$.generatedImage.error') <> '') THEN 2
      ELSE 1 END`
}

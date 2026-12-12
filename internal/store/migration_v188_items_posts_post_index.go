package store

// Migration v188 indexes the posts (items.posts = PostsPost) by thread and
// turn, for an answer's read mark (MarkThreadReadThrough): its guard
// against another turn's unread post reads the thread's posts first, so on
// a thread with none it reads one empty index range rather than every
// completed turn's rows. The index holds only posts, so it costs nothing
// until a post exists. Its predicate's literal is the one the guard writes
// (strconv.Itoa(PostsPost)), which lets the planner prove it at prepare.
const itemsPostsPostIndexMigrationVersion = 188

const itemsPostsPostIndexV188SQL = `
CREATE INDEX idx_items_posts_post ON items(thread_id, turn_index) WHERE posts = 2;
`

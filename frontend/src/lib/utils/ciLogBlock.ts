// The CI log view's unit of lines: the block cache (stores/ciLogBlocks)
// reads and keeps a block at a time, and the view and its find place a
// line in the row of its block.

/** Lines per block: a row of the view shows at most one block's lines. */
export const CI_LOG_BLOCK_LINES = 200;

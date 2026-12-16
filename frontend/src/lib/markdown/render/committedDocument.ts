import {
	createDocumentContextCache,
	createParseBlocksCache,
	documentContextOf,
	emptyDocumentContext,
	mayNeedDocumentContext,
	parseBlocks,
	updateParseBlockStringMaterialization,
	type BlockRevision,
	type DocumentContextCache,
	type DocumentForge,
	type Extension,
	type ForgeFactReader,
	type ParseBlocksCache,
	type ProvenAppend
} from '../parser';

const NO_EXTENSIONS: Extension[] = [];
const NO_BLOCKS = createParseBlocksCache();

/** One publication of the same mutable block array the parser updates.
 * Only the current publication is valid, as with parseBlocks itself. */
export type CommittedBlocks = BlockRevision & {
	readonly extensions: Extension[] | undefined;
	readonly values: readonly string[];
	readonly path: ParseBlocksCache['lastPath'];
};

/** One parse serves the rendered prefix, its alignment and document facts.
 * On completion the prefix becomes the entire document. */
export class CommittedDocument {
	private readonly cache = createParseBlocksCache();
	private published?: CommittedBlocks;
	private facts?: DocumentContextCache;

	parse(content: string, extensions: Extension[] | undefined, append?: ProvenAppend): CommittedBlocks {
		const cache = this.cache;
		const values = parseBlocks(content, extensions, cache, append);
		if (cache.lastPath === 'unchanged' && this.published && this.published.extensions === extensions)
			return this.published;
		updateParseBlockStringMaterialization(cache, true);
		this.published = { cache, generation: cache.generation, extensions, values, path: cache.lastPath };
		return this.published;
	}

	context(blocks: CommittedBlocks, streaming: boolean, forge: DocumentForge, facts: ForgeFactReader | null) {
		// Never scan a growing prefix. A settled body without definitions
		// needs no per-block facts or retained document cache.
		const needed = streaming || mayNeedDocumentContext(blocks.cache.source.content, forge);
		if (!needed && !facts) {
			this.facts = undefined;
			return emptyDocumentContext(forge);
		}
		this.facts ??= createDocumentContextCache();
		return documentContextOf(needed ? blocks.cache : NO_BLOCKS, blocks.extensions ?? NO_EXTENSIONS, this.facts, forge, facts);
	}
}

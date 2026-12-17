import { createLifetime, type Lifetime } from '../../utils/lifetime';

type Listener = () => void;

export type InteractionRange = {
	readonly range: Range;
	readonly endpointAncestors: WeakSet<Node>;
};

type TrackerState = {
	document: Document;
	ranges: InteractionRange[];
	focusedAncestors: WeakSet<Node>;
	selectionPending: boolean;
	listeners: Set<Listener>;
	references: number;
	/** The document listeners, held while any interaction is acquired. */
	life: Lifetime;
};

export type DocumentInteraction = {
	readonly ranges: readonly InteractionRange[];
	readonly focusedAncestors: WeakSet<Node>;
	readonly selectionPending: boolean;
	release(): void;
};

const trackers = new WeakMap<Document, TrackerState>();

// Adding and removing a pointer listener per code block stalls WebKit.
// Share it while Markdown is mounted, including the gaps between blocks.
// The selection snapshot only lives while a block needs it.
const pointers = new WeakMap<Document, { users: number; release(): void }>();

export function retainDocumentPointers(document: Document): () => void {
	const current = pointers.get(document);
	if (current) {
		current.users++;
		return current.release;
	}
	const life = createLifetime();
	life.listen(document, 'pointerdown', event => {
		const state = trackers.get(document);
		if (!state) return;
		state.focusedAncestors = nodeAncestors(eventNode(event.target));
		notify(state);
	});
	const subscription = {
		users: 1,
		release() {
			if (--subscription.users) return;
			life.dispose();
			pointers.delete(document);
		}
	};
	pointers.set(document, subscription);
	return subscription.release;
}

function notify(state: TrackerState): void {
	for (const listener of state.listeners) listener();
}

function nodeAncestors(...nodes: Array<Node | null>): WeakSet<Node> {
	const ancestors = new WeakSet<Node>();
	for (const node of nodes) {
		let current: Node | null = node;
		while (current) {
			ancestors.add(current);
			current = current.parentNode ?? (current as ShadowRoot).host ?? null;
		}
	}
	return ancestors;
}

// Row retirement can run before the next selectionchange. Take one
// synchronous snapshot without retaining detached rows or their parents.
export function interactionAncestors(doc: Document): WeakSet<Node> {
	const selection = doc.getSelection();
	return nodeAncestors(doc.activeElement, selection?.anchorNode ?? null, selection?.focusNode ?? null);
}

function eventNode(target: EventTarget | null): Node | null {
	return target && typeof (target as Node).nodeType === 'number' ? target as Node : null;
}

function captureSelection(state: TrackerState): void {
	const selection = state.document.getSelection();
	const ranges: InteractionRange[] = [];
	if (selection && selection.rangeCount > 0) {
		for (let index = 0; index < selection.rangeCount; index++) {
			const raw = selection.getRangeAt(index);
			if (raw.collapsed) continue;
			const range = raw.cloneRange();
			ranges.push({
				range,
				endpointAncestors: nodeAncestors(range.startContainer, range.endContainer)
			});
		}
	}
	state.ranges = ranges;
	state.selectionPending = false;
}

function createTracker(document: Document): TrackerState {
	const state: TrackerState = {
		document,
		ranges: [],
		focusedAncestors: nodeAncestors(document.activeElement),
		selectionPending: false,
		listeners: new Set<Listener>(),
		references: 0,
		life: createLifetime(),
	};
	captureSelection(state);
	state.life.listen(document, 'selectstart', () => {
		state.selectionPending = true;
		notify(state);
	});
	state.life.listen(document, 'selectionchange', () => {
		captureSelection(state);
		notify(state);
	});
	state.life.listen(document, 'focusin', (event) => {
		state.focusedAncestors = nodeAncestors(eventNode(event.target));
		notify(state);
	});
	state.life.listen(document, 'focusout', (event) => {
		const next = eventNode(event.relatedTarget) ?? document.activeElement;
		state.focusedAncestors = nodeAncestors(next);
		notify(state);
	});
	state.life.add(retainDocumentPointers(document));
	trackers.set(document, state);
	return state;
}

function destroyTracker(state: TrackerState): void {
	state.life.dispose();
	trackers.delete(state.document);
}

/**
 * Keeps the live Selection API off append/retirement hot paths. Blink flushes
 * pending style when Selection.isCollapsed is read. Selection changes are
 * sparse document events, so one shared snapshot preserves active ranges
 * without turning every completed code block into a whole-message style pass.
 */
export function acquireDocumentInteraction(
	document: Document,
	listener: Listener,
): DocumentInteraction {
	const state = trackers.get(document) ?? createTracker(document);
	state.references++;
	state.listeners.add(listener);
	let released = false;
	return {
		get ranges() {
			return state.ranges;
		},
		get focusedAncestors() {
			return state.focusedAncestors;
		},
		get selectionPending() {
			return state.selectionPending;
		},
		release() {
			if (released) return;
			released = true;
			state.listeners.delete(listener);
			state.references--;
			if (state.references === 0) destroyTracker(state);
		},
	};
}

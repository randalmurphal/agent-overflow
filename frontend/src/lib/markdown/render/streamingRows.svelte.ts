import { invalidateReadingRow, setReadingPrefix } from '../../utils/readingPrefix';
import { observePanXIn, unobservePanXIn } from '../../utils/panXFade';
import { isBodyTable } from '../parser/geometry';
import type { Tokens } from '../parser/engine';
import type { RowSnapshot, StreamdownToken, THead, TRow } from '../parser';
import type { ListItemToken, ListToken } from '../parser/extensions/list';
import type { StreamdownContext } from './context.svelte';
import { reconcileParagraphGapsInNodes } from './paragraphSpacing';
import { attachStreamdownLiteralHost, type StreamdownLiteralHostHandle } from './literalHost';
import { renderStaticTokenHtml, renderOpenRow } from './staticHtml';

export type Row = TRow | ListItemToken;
export type RowGroup = { rows: Row[]; generation: number; snapshot?: RowSnapshot };

type Source = {
	readonly frameHtml: string;
	readonly group: RowGroup;
	readonly last: boolean;
	rowElement(index: number, tokens: StreamdownToken[]): Element | undefined;
	render(target: HTMLElement, start: number): void;
	stop(): void;
};

// The changing block supplies the tokens and any required components.
// The committed prefix owns the DOM through growth and handoff.
export class StreamingRows {
	current = $state.raw<Source>();
	constructor(readonly beforeRewrite: () => void) {}
}

export function rowGroup(tokens: StreamdownToken[]) {
	if (tokens.length !== 1) return;
	if (tokens[0].type === 'list') return { head: tokens[0], rows: tokens[0].tokens };
	if (tokens[0].type !== 'table' || !isBodyTable(tokens[0])) return;
	const [head, body] = tokens[0].tokens;
	return { head, rows: body.tokens };
}

export function renderRowFrame(head: THead | ListToken, streamdown: StreamdownContext) {
	if (head.type === 'list') return renderStaticTokenHtml([{ ...head, tokens: [] }], streamdown, '');
	return renderStaticTokenHtml([{
		type: 'table', raw: '', align: [], tokens: [head, { type: 'tbody', tokens: [] }]
	}], streamdown, '');
}

export function canSeal(tokens: { type: string }[]): boolean {
	for (const { type } of tokens) {
		if (type !== 'text' && type !== 'paragraph' && type !== 'space' && type !== 'td' && type !== 'th') return false;
	}
	return true;
}

function hasInteraction(root: Element, retained: number): boolean {
	// Only the open suffix gets remounted. Reading a finished row must
	// not keep the entire rest of a long table live.
	function affected(node: Node | null): boolean {
		if (!node || !root.contains(node)) return false;
		if (!retained || node === root) return true;
		const first = root.children[retained];
		return !!first && (first === node || !!(first.compareDocumentPosition(node) & Node.DOCUMENT_POSITION_FOLLOWING));
	}
	const doc = root.ownerDocument;
	const selection = doc.getSelection();
	return affected(doc.activeElement) || affected(selection?.anchorNode ?? null) || affected(selection?.focusNode ?? null);
}

// Keep the row and its finished cells in place through growth and commit.
// Replacing a table row repaints unrelated cells on WebKit.
export class OpenRows {
	readonly frameHtml: string;
	readonly frame: HTMLElement;
	private readonly body: HTMLElement;
	// The last static row can carry a literal host. Earlier static rows
	// are identified by their immutable tokens, without a second copy of
	// every row's markup. A component suffix owns all subsequent rows.
	private painted?: RowGroup;
	private staticCount = 0;
	private lastHtml?: string;
	private tail?:
		| { kind: 'components'; first: Row }
		| { kind: 'literal'; host: StreamdownLiteralHostHandle };

	constructor(target: HTMLElement, readonly index: number, readonly source: Source) {
		this.frameHtml = source.frameHtml;
		const template = target.ownerDocument.createElement('template');
		template.innerHTML = this.frameHtml;
		this.frame = template.content.firstElementChild as HTMLElement;
		this.body = this.frame.querySelector('tbody') ?? this.frame;
		this.frame.classList.add('md-volatile');
		this.frame.dataset.readingAnchorUnstable = '';
		target.appendChild(this.frame);
		observePanXIn([this.frame]);
	}

	update(streamdown: StreamdownContext, refresh: boolean, beforeRewrite: () => void) {
		const group = this.source.group;
		const { rows } = group;
		const count = this.staticCount;
		// Either a component suffix starts after the static rows, or the
		// last static row is still open. Its literal host belongs to it.
		const open = this.tail?.kind === 'components' ? count : Math.max(0, count - 1);
		let index = open;
		if (refresh || group.generation !== this.painted?.generation) {
			index = 0;
			if (!refresh) {
				while (index + 1 < rows.length && this.sealed(index, rows[index])) index++;
			}
		}
		// Protect the whole affected suffix before the first write. Reading
		// selection between writes forces layout for each replaced row.
		if ((index < count || this.tail) && hasInteraction(this.body, index)) beforeRewrite();

		let literal: Tokens.Text | undefined;
		let lastHtml: string | undefined;
		for (; index < rows.length; index++) {
			const row = rows[index];
			if (!refresh && this.tail?.kind === 'components' && row === this.tail.first) break;
			if (!refresh && index + 1 < rows.length && this.sealed(index, row)) continue;
			if (!canSeal(row.tokens)) break;
			let html: string | null;
			if (index === rows.length - 1 && this.source.last) {
				({ html, literal } = renderOpenRow(row, streamdown));
			} else {
				html = renderStaticTokenHtml([row], streamdown, '');
			}
			if (html === null) break;
			if (index + 1 === rows.length) lastHtml = html;
			if (index + 1 === count && html === this.lastHtml) continue;
			if (index === open) this.closeTail();
			this.paint(index, html);
		}
		if (index < count) {
			this.closeTail();
			for (let i = count; i > index; i--) this.body.lastElementChild!.remove();
		}

		this.painted = group;
		this.staticCount = index;
		// The component suffix and the last, still editable row may be
		// recycled. Everything before them keeps its content on append.
		const sealed = Math.min(index, rows.length - 1);
		setReadingPrefix(this.frame, sealed > 0 ? this.body.children[sealed - 1] : undefined);
		this.lastHtml = lastHtml;
		if (index < rows.length) {
			this.tail = { kind: 'components', first: rows[index] };
			this.source.render(this.body, index);
			return;
		}
		if (!literal) {
			this.closeTail();
			return;
		}
		// Bind after trimming: a correction can move the literal into a
		// previously finished row.
		if (this.tail?.kind !== 'literal') {
			this.closeTail();
			const span = this.body.lastElementChild?.querySelector<HTMLElement>('[data-streamdown-direct-append-safe]');
			if (!span) throw new Error('Missing streaming row literal host');
			this.tail = { kind: 'literal', host: attachStreamdownLiteralHost(span) };
		}
		this.tail.host.publish(literal, literal.text);
	}

	private closeTail() {
		if (this.tail?.kind === 'components') this.source.stop();
		else this.tail?.host.detach();
		this.tail = undefined;
	}

	private paint(index: number, html: string) {
		const box = this.body.ownerDocument.createElement(this.body.localName);
		box.innerHTML = html;
		const row = box.firstElementChild!;
		const previous = this.body.children[index];
		if (!previous) this.body.appendChild(row);
		else {
			invalidateReadingRow(previous);
			updateRow(previous, row);
		}
		if (this.body === this.frame) reconcileParagraphGapsInNodes([this.body.children[index]]);
	}

	private sealed(index: number, row: Row) {
		return index + 1 < this.staticCount && this.painted?.rows[index] === row;
	}

	get snapshot() {
		return this.painted?.snapshot;
	}

	finish(tokens: StreamdownToken[], streamdown: StreamdownContext): boolean {
		const group = rowGroup(tokens);
		if (!group || group.rows.length < this.staticCount || this.frameHtml !== renderRowFrame(group.head, streamdown)) return false;
		// The commit lexer shares unchanged rows by identity. Always
		// finish the last painted row to retire its literal host.
		for (let i = 0; i < group.rows.length; i++) {
			const token = group.rows[i];
			if (this.sealed(i, token)) continue;
			if (!canSeal(token.tokens)) return false;
			const html = renderStaticTokenHtml([token], streamdown, '');
			if (html === null) return false;
			if (i + 1 === this.staticCount && html === this.lastHtml) continue;
			this.closeTail();
			this.paint(i, html);
		}
		this.closeTail();
		this.frame.classList.remove('md-volatile');
		delete this.frame.dataset.readingAnchorUnstable;
		return true;
	}

	remove() {
		this.closeTail();
		unobservePanXIn([this.frame]);
		this.frame.remove();
	}
}

function sameShell(current: Node, next: Node): boolean {
	return current.cloneNode(false).isEqualNode(next.cloneNode(false));
}

// Replacing the cell itself makes the browser redo column layout even
// when only its text changed. A different span or alignment needs the new cell.
function updateRow(current: Element, next: Element) {
	if (!sameShell(current, next)) {
		current.replaceWith(next);
		return;
	}
	const children = Array.from(next.childNodes);
	for (const [i, child] of children.entries()) {
		const previous = current.childNodes[i];
		if (!previous) current.appendChild(child);
		else if (previous.isEqualNode(child)) continue;
		else if (previous instanceof HTMLTableCellElement && sameShell(previous, child)) {
			previous.replaceChildren(...Array.from(child.childNodes));
		} else previous.replaceWith(child);
	}
	while (current.childNodes.length > children.length) current.lastChild!.remove();
}

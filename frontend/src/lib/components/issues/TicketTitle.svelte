<script lang="ts">
  // A ticket's title, and its editor: a control beside it (shown on hover
  // or focus of the title, always under compact) and the header menu's
  // Title… open one line of text holding the title, selected. Enter saves
  // and Escape cancels; a title of no text is not sent, and one left as it
  // was closes with no write. The text and the title it was edited from
  // are the ticket's draft (`ticketDraft`), so the editor is open while
  // one is held and comes back with it after a remount; a refusal keeps
  // it. The title itself stays plain text a person can select.
  import Pencil from '@lucide/svelte/icons/pencil';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import TicketWriteNote from './TicketWriteNote.svelte';
  import { fitTextarea } from '../../utils/fitTextarea';
  import { isEnterKey } from '../../utils/localEnter';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { dropTicketDraft, setTicketDraft, ticketDraft, ticketWrite } from '../../stores/trackerTicketWrites.svelte';
  import type { WriteOutcome } from '../../stores/trackerWriteOutcome';

  interface Props {
    title: string;
    editable: boolean;
    onSave: (title: string) => Promise<WriteOutcome | null>;
    ticketKey: string;
    target: string;
    fieldName: (id: string) => string;
  }

  let { title, editable, onSave, ticketKey, target, fieldName }: Props = $props();

  const pending = $derived(ticketWrite(ticketKey, target)?.pending ?? false);
  const draft = $derived(ticketDraft(ticketKey, target));
  // A title is one line: a pasted line break is a space.
  const typed = $derived(draft ? draft.text.replace(/\s*[\r\n]+\s*/g, ' ').trim() : '');
  let textarea: HTMLTextAreaElement | undefined = $state();

  /** Opens the editor, as the header's menu row does. */
  export function edit(): void {
    if (!editable || draft) return;
    setTicketDraft(ticketKey, target, title, title);
    queueMicrotask(() => {
      textarea?.focus({ preventScroll: true });
      textarea?.select();
    });
  }

  function cancel(): void {
    dropTicketDraft(ticketKey, target);
  }

  // An applied save drops the draft, which closes the editor.
  async function save(): Promise<void> {
    if (pending || !draft || !typed) return;
    if (typed === draft.from) {
      cancel();
      return;
    }
    await onSave(typed);
  }

  function onKeydown(event: KeyboardEvent): void {
    if (isImeComposingEvent(event)) return;
    if (isEnterKey(event)) {
      event.preventDefault();
      if (!event.repeat) void save();
    } else if (event.key === 'Escape' && !pending) {
      event.preventDefault();
      event.stopPropagation();
      cancel();
    }
  }
</script>

{#if draft}
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="flex flex-col gap-1.5" onkeydown={onKeydown}>
    <textarea
      bind:this={textarea}
      use:fitTextarea
      value={draft.text}
      oninput={(event) => setTicketDraft(ticketKey, target, event.currentTarget.value, draft.from)}
      rows="1"
      class="w-full resize-none rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-2 py-1 text-base font-medium leading-snug text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
      aria-label="Title"
      data-testid="ticket-title-editor"
      disabled={pending}
    ></textarea>
    <div class="flex items-center gap-1.5">
      <Button size="sm" variant="primary" disabled={pending || !typed} testId="ticket-title-save" onclick={() => { void save(); }}>Save</Button>
      <Button size="sm" variant="ghost" disabled={pending} testId="ticket-title-cancel" onclick={cancel}>Cancel</Button>
    </div>
  </div>
{:else}
  <div class="group/title flex min-w-0 items-start gap-1">
    <h2 class="min-w-0 text-base font-medium leading-snug text-fg [overflow-wrap:anywhere]" data-testid="ticket-title">{title}</h2>
    {#if editable}
      <span class="shrink-0 opacity-0 focus-within:opacity-100 group-hover/title:opacity-100 compact:opacity-100">
        <IconButton label="Edit the title" size="xs" testId="ticket-title-edit" onClick={edit}>
          {#snippet children()}<Icon icon={Pencil} size={12} strokeWidth={2} />{/snippet}
        </IconButton>
      </span>
    {/if}
  </div>
{/if}
<TicketWriteNote {ticketKey} {target} {fieldName} />

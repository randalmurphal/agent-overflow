<script lang="ts">
  // A ticket value typed in place: Enter saves the trimmed text when it
  // changed (empty clears the field), Escape and leaving put it back
  // (`onDone`); going with the field (an unmount) is not leaving, so a
  // holder of the text (`onTyped`) keeps it. It takes focus when a person
  // opened it (a Popover holding it focuses it once it shows, by
  // `data-autofocus`); typing resumed with its field (`resumed`) brings the text
  // back and leaves focus where it is. A number or date input whose text is not a number or not a
  // whole date holds an empty value, as a cleared one does; Enter on it
  // saves nothing and says what the field takes (`invalid`), so a typo
  // never clears the field. The ticket's field rows and a Board card's
  // estimate both type through it.
  import { focusInParent } from '../../utils/scroll/reveal';
  import { isLocalEnter } from '../../utils/localEnter';
  import { isImeComposingEvent } from '../../utils/imeComposition';

  interface Props {
    label: string;
    input: 'text' | 'number' | 'date';
    /** The value as typed text now. */
    text: string;
    onSave: (text: string) => void;
    /** Typing ended: saved, put back or left. */
    onDone: () => void;
    /** What the field takes, after Enter on text it cannot hold; empty
     * otherwise. */
    invalid?: string;
    /** The text typed so far when typing resumes (`TypingHold`). */
    typed?: string;
    /** Each change of the text typed, for its holder. */
    onTyped?: (text: string) => void;
    /** Typing resumed as its field came back, not opened by a person. */
    resumed?: boolean;
  }

  let { label, input, text, onSave, onDone, invalid = $bindable(''), typed, onTyped, resumed = false }: Props = $props();

  // svelte-ignore state_referenced_locally
  let draft = $state(typed ?? text);
  let el: HTMLInputElement | undefined;
  // svelte-ignore state_referenced_locally
  const opened = !resumed;
  function focusWhenOpened(node: HTMLInputElement): void {
    invalid = '';
    if (opened) focusInParent(node);
  }

  const TAKES: Readonly<Record<'number' | 'date', string>> = {
    number: 'Type a number, or clear the field.',
    date: 'Pick a whole date, or clear the field.',
  };

  // Chromium blurs a focused input as it is removed, with the input still
  // connected: only a blur that leaves it on the page is leaving.
  function left(): void {
    const input = el;
    queueMicrotask(() => {
      if (input?.isConnected) onDone();
    });
  }

  function onKeydown(event: KeyboardEvent): void {
    if (isImeComposingEvent(event)) return;
    if (isLocalEnter(event)) {
      event.preventDefault();
      if (input !== 'text' && el?.validity.badInput) {
        invalid = TAKES[input];
        return;
      }
      // Read before `onDone`, which may close the editor that gave them.
      const next = draft.trim();
      const changed = next !== text;
      const save = onSave;
      onDone();
      if (changed) save(next);
    } else if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      onDone();
    }
  }
</script>

<input
  bind:this={el}
  {@attach focusWhenOpened}
  value={draft}
  type={input}
  class="min-w-0 flex-1 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-1.5 py-0.5 text-sm text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
  aria-label={label}
  data-testid="ticket-field-input"
  data-autofocus={opened ? '' : undefined}
  aria-invalid={invalid ? true : undefined}
  oninput={(event) => { draft = event.currentTarget.value; invalid = ''; onTyped?.(draft); }}
  onkeydown={onKeydown}
  onblur={left}
/>

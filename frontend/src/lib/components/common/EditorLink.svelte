<script lang="ts">
  import type { BackendKey } from '../../transport/backendKey';
  // A path reads the file in AO. An icon explicitly requests the editor.
  // Both use the checkout and computer that own the original link.

  import Edit3 from '@lucide/svelte/icons/edit-3';
  import Icon from '../primitives/Icon.svelte';
  import { openFile } from '../../stores/fileOpen';
  import { openInEditor, openWorkspaceInEditor } from '../../stores/openInEditor';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { openInEditorLabel } from '../../utils/editorLinkLabel';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import { hasScope, scopeGrant } from '../../transport/scopes';

  interface Props {
    backend: BackendKey;
    path: string;
    /** 1-indexed line number; 0 means "no cursor placement". */
    line?: number;
    /** 1-indexed column; 0 means "no cursor placement". */
    col?: number;
    /** Absolute base directory used to resolve a relative `path`.
     *  Diff cards, tool result file paths, and per-thread surfaces
     *  pass `pane.thread.workspacePath`. Project-root callers (sidebar,
     *  chat header badge) pass an absolute path and can omit this. */
    workspacePath?: string;
    /** When true, renders as a 16px icon button. Used in click-conflict
     *  surfaces where a parent button also handles clicks. */
    asIcon?: boolean;
    folder?: boolean;
    /** Stop the click event from bubbling so a wrapping button's
     *  onclick (toggle, expand, select) doesn't also fire. */
    stopPropagation?: boolean;
    /** Override the visible label. Inline mode falls back to `path`. */
    label?: string;
    /** Override the target text used inside the generated
     *  `Open <target> in editor` aria/title text. */
    openLabel?: string;
    /** Complete accessibility label for icon/action callers that need
     *  custom wording instead of the generated open-in-editor text. */
    ariaLabel?: string;
    /** Complete tooltip text. Defaults to `ariaLabel`. */
    title?: string;
    /** Inline mode colour treatment. Default keeps existing accent-link
     *  styling; inherit lets dense rows make the surrounding text carry
     *  the idle colour and reveal link affordance on hover/focus. */
    tone?: 'accent' | 'inherit';
    class?: string;
  }

  let { backend,
    path,
    line = 0,
    col = 0,
    workspacePath = '',
    asIcon = false,
    folder = false,
    stopPropagation = false,
    label,
    openLabel,
    ariaLabel,
    title,
    tone = 'accent',
    class: className = '',
  }: Props = $props();

  // Opening a file in an editor acts on the host desktop.
  const grant = $derived(scopeGrant('files:read', backend));
  const disabled = $derived(asIcon ? !hasScope('host') : grant !== 'granted');
  const targetLabel = $derived(openLabel ?? label ?? path);
  const generatedAriaLabel = $derived(asIcon ? openInEditorLabel(targetLabel, line, col) : `View ${targetLabel}`);
  const effectiveAriaLabel = $derived(ariaLabel ?? generatedAriaLabel);
  const effectiveTitle = $derived(title ?? effectiveAriaLabel);
  const inlineToneClass = $derived(
    tone === 'inherit' ? 'text-inherit hover:underline' : 'text-accent hover:underline',
  );

  async function handleClick(e: MouseEvent): Promise<void> {
    // Anchor's default href="#" navigation would scroll to top; cancel
    // it before the await so the route never changes even on a binding
    // failure.
    e.preventDefault();
    if (stopPropagation) e.stopPropagation();
    if (disabled) return;
    try {
      if (folder) await openWorkspaceInEditor(backend, path, '');
      else if (asIcon) await openInEditor(backend, path, line, col, workspacePath, '');
      else await openFile(e, e.currentTarget as Element, { backend, path, line, col, workspacePath });
    } catch (err) {
      addErrorToast(errString(err), err);
    }
  }
</script>

{#if disabled && !asIcon}
  <span
    data-testid="editor-link-disabled"
    data-path={path}
    class={['text-inherit', className].join(' ')}
    title={grantBlockedTitle(grant)}
  >
    {label ?? path}
  </span>
{:else if !disabled && asIcon}
  <button
    type="button"
    onclick={handleClick}
    aria-label={effectiveAriaLabel}
    title={effectiveTitle}
    data-testid="editor-link-icon"
    data-path={path}
    class={[
      'inline-flex items-center justify-center rounded text-fg-subtle',
      'hover:text-accent hover:bg-surface-2/40 cursor-pointer',
      'transition-colors h-5 w-5 shrink-0',
      'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
      className,
    ].join(' ')}
  >
    <Icon icon={Edit3} size={12} strokeWidth={2} class="opacity-90" />
  </button>
{:else if !disabled}
  <!-- The brief calls for `<a href="#">` semantics (focusable inline link
       look). Svelte's a11y rule rejects href="#"; a <button> with
       role="link" keeps the inline-link affordance without the unsafe
       href. tabindex=0 + Enter/Space activation come for free with
       <button>. The font-[inherit] override keeps the surrounding
       paragraph's font family / size — browsers reset both on <button>
       by default. Inline links default to accent text; dense rows can
       opt into inherited idle colour while preserving hover/focus link
       affordance. -->
  <button
    type="button"
    role="link"
    onclick={handleClick}
    aria-label={effectiveAriaLabel}
    title={effectiveTitle}
    data-testid="editor-link"
    data-path={path}
    class={[
      'cursor-pointer bg-transparent border-0 p-0 text-left',
      'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 rounded',
      inlineToneClass,
      className,
    ].join(' ')}
    style="font: inherit;"
  >
    {label ?? path}
  </button>
{/if}

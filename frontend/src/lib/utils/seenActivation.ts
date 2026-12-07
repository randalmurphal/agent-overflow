import type { Attachment } from 'svelte/attachments';
import { createLifetime, type Lifetime } from './lifetime';
import { isEnterKey } from './localEnter';

// The keys that activate a button.
function activates(event: KeyboardEvent): boolean {
  return event.key === ' ' || isEnterKey(event);
}

/**
 * Makes a control act on what the reader saw when they began to press it,
 * not on what a reload put under it before the click.
 *
 * An activation starts on the control's primary pointerdown, or on its
 * keydown of Space or Enter, and captures `read()` then. The control's
 * click runs `run` with that capture and ends the activation. One that
 * ends without a click on the control is retired: a pointercancel, a
 * pointer released anywhere or Space or Enter released with no click on
 * it after, or the control losing focus. A click with no activation
 * (assistive technology, a programmatic click) runs with `read()` at the
 * click: nothing was seen before it. `run` also gets the click, for its
 * modifier keys. The capture is the control's own; no state
 * is shared between controls.
 */
export function seenActivation<T>(read: () => T, run: (seen: T, click: MouseEvent) => void): Attachment<HTMLElement> {
  return (node) => {
    const life = createLifetime();
    let seen: { value: T } | null = null;
    // Owns the window listeners and the deferred retire of one activation.
    let activation: Lifetime | null = null;

    const retire = (): void => {
      seen = null;
      activation?.dispose();
      activation = null;
    };
    // The click a release makes is dispatched in the same task as the
    // release: the activation outlives the release only until then.
    const onRelease = (): void => {
      activation?.timeout(retire, 0);
    };
    const onKeyUp = (event: KeyboardEvent): void => {
      if (activates(event)) onRelease();
    };
    const start = (): void => {
      retire();
      seen = { value: read() };
      activation = life.child();
      activation.listen(window, 'pointerup', onRelease, true);
      activation.listen(window, 'pointercancel', retire, true);
      activation.listen(window, 'keyup', onKeyUp, true);
    };
    const onPointerDown = (event: PointerEvent): void => {
      if (event.button === 0) start();
    };
    const onKeyDown = (event: KeyboardEvent): void => {
      if (!activates(event)) return;
      // A held key repeats: the activation began at the first keydown.
      if (event.repeat && seen) return;
      start();
    };
    const onClick = (event: MouseEvent): void => {
      const value = seen ? seen.value : read();
      retire();
      run(value, event);
    };

    life.listen(node, 'pointerdown', onPointerDown);
    life.listen(node, 'keydown', onKeyDown);
    life.listen(node, 'blur', retire);
    life.listen(node, 'click', onClick);
    return life.dispose;
  };
}

/**
 * Delegated variant of `seenActivation` for lists/blocks with many buttons:
 * attaches one set of listeners on the container instead of 4 per button,
 * resolving the control via `match(target)` and preserving identical press-to-
 * click capture semantics.
 */
export function delegatedSeenActivation<T>(
  match: (target: EventTarget | null) => HTMLElement | null,
  read: (control: HTMLElement) => T | null,
  run: (seen: T, click: MouseEvent) => void,
): Attachment<HTMLElement> {
  return (container) => {
    const life = createLifetime();
    let seenControl: HTMLElement | null = null;
    let seenValue: T | null = null;
    let hasSeen = false;
    let activation: Lifetime | null = null;

    const retire = (): void => {
      seenControl = null;
      seenValue = null;
      hasSeen = false;
      activation?.dispose();
      activation = null;
    };
    const onRelease = (): void => {
      activation?.timeout(retire, 0);
    };
    const onKeyUp = (event: KeyboardEvent): void => {
      if (activates(event)) onRelease();
    };
    const start = (control: HTMLElement): void => {
      retire();
      const val = read(control);
      if (val === null) return;
      seenControl = control;
      seenValue = val;
      hasSeen = true;
      activation = life.child();
      activation.listen(window, 'pointerup', onRelease, true);
      activation.listen(window, 'pointercancel', retire, true);
      activation.listen(window, 'keyup', onKeyUp, true);
    };
    const onPointerDown = (event: PointerEvent): void => {
      if (event.button !== 0) return;
      const control = match(event.target);
      if (control) start(control);
    };
    const onKeyDown = (event: KeyboardEvent): void => {
      if (!activates(event)) return;
      const control = match(event.target);
      if (!control) return;
      if (event.repeat && hasSeen && seenControl === control) return;
      start(control);
    };
    const onFocusOut = (event: FocusEvent): void => {
      if (hasSeen && seenControl && event.target === seenControl) retire();
    };
    const onClick = (event: MouseEvent): void => {
      const control = match(event.target);
      if (!control) return;
      const value = hasSeen && seenControl === control ? seenValue : read(control);
      retire();
      if (value !== null) run(value, event);
    };

    life.listen(container, 'pointerdown', onPointerDown);
    life.listen(container, 'keydown', onKeyDown);
    life.listen(container, 'focusout', onFocusOut);
    life.listen(container, 'click', onClick);
    return life.dispose;
  };
}

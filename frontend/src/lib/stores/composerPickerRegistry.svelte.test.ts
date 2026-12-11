import { describe, expect, it, vi } from 'vitest';
import {
  isAnyComposerPickerOpen,
  openComposerPicker,
  registerComposerPicker,
  toggleComposerPicker,
  type ComposerPickerHandle,
} from './composerPickerRegistry.svelte';

function makeHandle(): {
  handle: ComposerPickerHandle;
  open: ReturnType<typeof vi.fn>;
  close: ReturnType<typeof vi.fn>;
  isOpen: ReturnType<typeof vi.fn>;
  setOpen: (v: boolean) => void;
} {
  let _open = false;
  const isOpen = vi.fn(() => _open);
  const open = vi.fn(() => {
    _open = true;
  });
  const close = vi.fn(() => {
    _open = false;
  });
  return {
    handle: { isOpen, open, close },
    open,
    close,
    isOpen,
    setOpen: (v) => {
      _open = v;
    },
  };
}

describe('composerPickerRegistry', () => {
  describe('toggleComposerPicker', () => {
    it('calls open() when the picker is closed and close() when open', () => {
      const a = makeHandle();
      registerComposerPicker('pane-main', 'model', a.handle);
      expect(toggleComposerPicker('pane-main', 'model')).toBe(true);
      expect(a.open).toHaveBeenCalledTimes(1);
      expect(a.close).not.toHaveBeenCalled();

      expect(toggleComposerPicker('pane-main', 'model')).toBe(true);
      expect(a.close).toHaveBeenCalledTimes(1);
    });

    it('returns false for missing handles or null paneId', () => {
      const a = makeHandle();
      registerComposerPicker('pane-main', 'model', a.handle);
      expect(toggleComposerPicker('pane-main', 'options')).toBe(false);
      expect(toggleComposerPicker('pane-other', 'model')).toBe(false);
      expect(toggleComposerPicker(null, 'model')).toBe(false);
      expect(a.open).not.toHaveBeenCalled();
    });

    it('routes per pane in multi-pane mode and supports openComposerPicker without toggling closed', () => {
      const a = makeHandle();
      const b = makeHandle();
      registerComposerPicker('pane-main', 'options', a.handle);
      registerComposerPicker('pane-secondary', 'options', b.handle);

      expect(openComposerPicker('pane-secondary', 'options')).toBe(true);
      expect(openComposerPicker('pane-secondary', 'options')).toBe(true);
      expect(b.open).toHaveBeenCalledTimes(2);
      expect(b.close).not.toHaveBeenCalled();
      expect(a.open).not.toHaveBeenCalled();
    });
  });

  describe('register cleanup', () => {
    it('removes the handle without evicting a newer registration for the same key', () => {
      const a = makeHandle();
      const b = makeHandle();
      const cleanupA = registerComposerPicker('pane-main', 'model', a.handle);
      const cleanupB = registerComposerPicker('pane-main', 'model', b.handle);
      cleanupA();
      expect(toggleComposerPicker('pane-main', 'model')).toBe(true);
      expect(b.open).toHaveBeenCalledTimes(1);
      expect(a.open).not.toHaveBeenCalled();
      cleanupB();
      expect(toggleComposerPicker('pane-main', 'model')).toBe(false);
    });
  });

  describe('isAnyComposerPickerOpen', () => {
    it('reports true iff any registered picker is open', () => {
      expect(isAnyComposerPickerOpen()).toBe(false);
      const a = makeHandle();
      const b = makeHandle();
      registerComposerPicker('pane-main', 'model', a.handle);
      registerComposerPicker('pane-main', 'options', b.handle);
      expect(isAnyComposerPickerOpen()).toBe(false);
      b.setOpen(true);
      expect(isAnyComposerPickerOpen()).toBe(true);
    });
  });
});

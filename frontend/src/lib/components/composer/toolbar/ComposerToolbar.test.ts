import { makeThread as makeBaseThread } from '../../../../test/helpers/chat';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';

import ComposerToolbar from './ComposerToolbar.svelte';
import { createThreadPane, type ThreadPane } from '../../../stores/thread.svelte';
import { setBindingMock } from '../../../../test/mocks/bindings-app';
import { modelCatalog } from '../../../../test/helpers/modelCatalog';
import type { Thread } from '../../../types/models';
import type { SendButtonAction } from './sendButtonTypes';

interface ToolbarTestProps {
  pane: ThreadPane;
  canSend: boolean;
  isTurnActive: boolean;
  sendLabel: string;
  sendAction: SendButtonAction;
  hasCurrentPlan: boolean;
  onSend: () => void;
  onInterrupt: () => void;
}

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    title: 'Test',
    workspacePath: '/tmp',
    projectPath: '/tmp',
    mode: 'plan',
    model: 'claude-opus-4-7',
    reasoningEffort: 'xhigh',
    contextWindow: 1000000,
    runtimeMode: 'full-access',
    ...overrides,
  });
}

function toolbarProps(
  pane = (() => {
    const p = createThreadPane();
    p.replaceThread(makeFixtureThread());
    return p;
  })(),
  overrides: Partial<ToolbarTestProps> = {},
): ToolbarTestProps {
  return {
    pane,
    canSend: true,
    isTurnActive: false,
    sendLabel: 'Implement',
    sendAction: 'implement' as const,
    hasCurrentPlan: true,
    onSend: () => {},
    onInterrupt: () => {},
    ...overrides,
  };
}

function renderToolbar(thread: Thread = makeFixtureThread()) {
  const pane = createThreadPane();
  pane.replaceThread(thread);
  return render(ComposerToolbar, { props: toolbarProps(pane) });
}

function installToolbarDimensions(
  requiredFullWidth: number | (() => number),
  availableWidth = 520,
  compactSavings = 120,
  tightSavings = 80,
) {
  const clientSpy = vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get')
    .mockImplementation(function clientWidth(this: HTMLElement) {
      return this.dataset.testid === 'composer-toolbar' ? availableWidth : 0;
    });
  const scrollSpy = vi.spyOn(HTMLElement.prototype, 'scrollWidth', 'get')
    .mockImplementation(function scrollWidth(this: HTMLElement) {
      const width = typeof requiredFullWidth === 'function'
        ? requiredFullWidth()
        : requiredFullWidth;
      if (this.dataset.testid !== 'composer-toolbar') return 0;
      if (this.dataset.density === 'full' || this.dataset.density === undefined) return width;
      if (this.dataset.density === 'summary') return width - 40;
      if (this.dataset.density === 'compact') return width - compactSavings;
      return width - compactSavings - tightSavings;
    });

  return () => {
    clientSpy.mockRestore();
    scrollSpy.mockRestore();
  };
}

describe('<ComposerToolbar>', () => {
  let restoreAnimationFrame: (() => void) | undefined;
  let restoreDimensions: (() => void) | undefined;

  beforeEach(() => {
    setBindingMock('ListChatBarFavorites', async () => []);
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    const frame = vi.spyOn(window, 'requestAnimationFrame')
      .mockImplementation((callback: FrameRequestCallback) => {
        callback(0);
        return 0;
      });
    const cancel = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation(() => {});
    restoreAnimationFrame = () => {
      frame.mockRestore();
      cancel.mockRestore();
    };
  });

  afterEach(() => {
    restoreDimensions?.();
    restoreDimensions = undefined;
    restoreAnimationFrame?.();
    restoreAnimationFrame = undefined;
  });

  it.each([
    { name: 'keeps full density when contents fit', width: 460, density: 'full' },
    { name: 'steps to compact when full width overflows', width: 600, density: 'compact' },
    { name: 'steps to tight when compact floor still overflows', width: 700, density: 'tight' },
  ])('$name', async ({ width, density }) => {
    restoreDimensions = installToolbarDimensions(width);
    const { getByTestId } = renderToolbar();

    await waitFor(() => {
      expect(getByTestId('composer-toolbar')).toHaveAttribute('data-density', density);
    });
  });

  it('preserves input focus through a touch click and allows mouse focus', () => {
    const { getByTestId } = renderToolbar();
    const send = getByTestId('composer-send');
    for (const pointerType of ['touch', 'mouse']) {
      const pointer = new PointerEvent('pointerdown', { pointerType, bubbles: true, cancelable: true });
      send.dispatchEvent(pointer);
      expect(pointer.defaultPrevented).toBe(false);
      const down = new MouseEvent('mousedown', { bubbles: true, cancelable: true });
      send.dispatchEvent(down);
      expect(down.defaultPrevented).toBe(pointerType === 'touch');
    }
  });

  it('offers options in the model picker for claude, omitting them for claude-tui', async () => {
    restoreAnimationFrame?.();
    const claude = renderToolbar(makeFixtureThread({ provider: 'claude', mode: 'chat' }));
    expect(claude.queryByTestId('composer-options-trigger')).toBeNull();
    await fireEvent.click(claude.getByTestId('composer-model-menu-trigger'));
    expect(claude.getByTestId('composer-options-trigger')).toBeInTheDocument();
    expect(claude.getByTestId('composer-model-menu-trigger')).toBeInTheDocument();
    claude.unmount();

    const tuiPane = createThreadPane();
    tuiPane.replaceThread(makeFixtureThread({ provider: 'claude-tui', mode: 'chat' }));
    const tuiNoPlan = render(ComposerToolbar, {
      props: toolbarProps(tuiPane, { hasCurrentPlan: false }),
    });
    await fireEvent.click(tuiNoPlan.getByTestId('composer-model-menu-trigger'));
    expect(tuiNoPlan.queryByTestId('composer-options-trigger')).toBeNull();
    expect(tuiNoPlan.getByTestId('composer-model-menu-trigger')).toBeInTheDocument();
  });

  it('remeasures on child width change without a container resize', async () => {
    restoreAnimationFrame?.();
    const pendingFrames: FrameRequestCallback[] = [];
    const frameSpy = vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => {
      pendingFrames.push(cb);
      return pendingFrames.length;
    });
    const cancelSpy = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation(() => {});
    restoreAnimationFrame = () => {
      frameSpy.mockRestore();
      cancelSpy.mockRestore();
    };
    const flushFrames = () => {
      while (pendingFrames.length > 0) {
        pendingFrames.shift()!(0);
      }
    };

    let requiredWidth = 480;
    restoreDimensions = installToolbarDimensions(() => requiredWidth, 520, 120, 80);

    const OriginalRO = window.ResizeObserver;
    const observers: Array<{ callback: ResizeObserverCallback; targets: Set<Element> }> = [];
    class FakeResizeObserver {
      private record: { callback: ResizeObserverCallback; targets: Set<Element> };
      constructor(callback: ResizeObserverCallback) {
        this.record = { callback, targets: new Set() };
        observers.push(this.record);
      }
      observe(target: Element) { this.record.targets.add(target); }
      unobserve(target: Element) { this.record.targets.delete(target); }
      disconnect() { this.record.targets.clear(); }
    }
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);

    try {
      const { getByTestId } = renderToolbar();
      flushFrames();
      const toolbar = getByTestId('composer-toolbar');
      expect(toolbar).toHaveAttribute('data-density', 'full');

      requiredWidth = 600;
      const modelTrigger = toolbar.querySelector('[data-composer-toolbar-model]')!;
      for (const obs of observers) {
        if (obs.targets.has(modelTrigger)) {
          obs.callback([], obs as unknown as ResizeObserver);
        }
      }
      flushFrames();
      await waitFor(() => {
        expect(toolbar).toHaveAttribute('data-density', 'compact');
      });
    } finally {
      vi.stubGlobal('ResizeObserver', OriginalRO);
    }
  });
});

// Shared happy-dom geometry scaffolding for the scroll controller test
// suites (index.svelte.test.ts choreography, scrollInterleavings.test.ts
// invariants). happy-dom doesn't measure layout, so tests stub
// scrollHeight / clientHeight / scrollTop on the scroll element via
// Object.defineProperty and mutate the underlying numbers to simulate
// content growth, composer height changes, viewport resizes, and native
// browser clamps. Not a vitest file — no test hooks; the suites own
// their own clocks and lifecycles.

import type { ContentGeometrySample } from '../virtual/types';
import type { UseStickToBottomController } from './types';

/** Drive a controller through the same subscription as a mounted list. */
export function connectTestList(controller: UseStickToBottomController) {
  let receive: ((sample: ContentGeometrySample) => void) | undefined;
  controller.virtualizerHost.connect({
    beginReading() {},
    handleScroll() {},
    restoreRange() {},
    noteScrollTopWritten() {},
    subscribeContentGeometry(listener) {
      receive = listener;
      return () => { receive = undefined; };
    },
  });
  return (sample: ContentGeometrySample) => {
    if (!receive) throw new Error('Test list has no attached scroller');
    receive(sample);
  };
}

export interface Geometry {
  scrollHeight: number;
  clientHeight: number;
  scrollTop: number;
  contentHeight: number;
}

export interface StubGeometryOptions {
  setScrollTop?: (value: number, geom: Geometry) => void;
}

export function stubGeometry(
  scrollEl: HTMLElement,
  contentEl: HTMLElement,
  geom: Geometry,
  options: StubGeometryOptions = {},
): void {
  Object.defineProperty(scrollEl, 'scrollHeight', { configurable: true, get: () => geom.scrollHeight });
  Object.defineProperty(scrollEl, 'clientHeight', { configurable: true, get: () => geom.clientHeight });
  Object.defineProperty(scrollEl, 'scrollTop', {
    configurable: true,
    get: () => geom.scrollTop,
    set: (v: number) => {
      if (options.setScrollTop) {
        options.setScrollTop(v, geom);
        return;
      }
      geom.scrollTop = Math.max(0, Math.min(v, geom.scrollHeight - geom.clientHeight));
    },
  });
  Object.defineProperty(scrollEl, 'scrollBy', {
    configurable: true,
    value: (arg: ScrollToOptions | number, y?: number) => {
      const top = typeof arg === 'number' ? (y ?? 0) : (arg?.top ?? 0);
      scrollEl.scrollTop = geom.scrollTop + top;
    },
  });
  Object.defineProperty(contentEl, 'scrollHeight', { configurable: true, get: () => geom.contentHeight });
}

export class MockResizeObserver {
  static instances: MockResizeObserver[] = [];
  callback: ResizeObserverCallback;
  observed: Element[] = [];
  constructor(cb: ResizeObserverCallback) {
    this.callback = cb;
    MockResizeObserver.instances.push(this);
  }
  observe(el: Element): void {
    this.observed.push(el);
  }
  unobserve(): void {}
  disconnect(): void {
    this.observed = [];
  }
  fire(el: Element, height: number, width = 0): void {
    this.fireTogether([el, height, width]);
  }

  fireTogether(...sizes: [Element, number, number?][]): void {
    this.callback(
      sizes.map(([target, height, width = 0]) => ({
        target,
        contentRect: new DOMRect(0, 0, width, height),
        borderBoxSize: [],
        contentBoxSize: [],
        devicePixelContentBoxSize: [],
      })),
      this,
    );
  }
}

// Which edges of a vertical scroller have more content past them, for an
// edge fade.
import { createLifetime } from './lifetime';

export interface ScrollEdges {
  readonly start: boolean;
  readonly end: boolean;
}

/** An attachment that reports a scroller's edges now and whenever they change. */
export function trackScrollEdges(report: (edges: ScrollEdges) => void): (node: HTMLElement) => () => void {
  return (node) => {
    let last: ScrollEdges | null = null;
    const measure = (): void => {
      const start = node.scrollTop > 1;
      const end = node.scrollTop + node.clientHeight < node.scrollHeight - 1;
      if (last?.start === start && last.end === end) return;
      last = { start, end };
      report(last);
    };
    const life = createLifetime();
    life.listen(node, 'scroll', measure, { passive: true });
    // The scroller's own size, and rows added to it or removed.
    life.observe(new ResizeObserver(measure), node);
    life.observe(new MutationObserver(measure), node, { childList: true });
    measure();
    return life.dispose;
  };
}

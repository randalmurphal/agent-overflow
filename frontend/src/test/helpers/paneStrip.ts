import { onTestFinished } from 'vitest';

/** Leave part of a pane outside a scrollable strip, as it can be while
 * the next pane is being revealed or the reader is using both. */
export function inPaneStrip(host: HTMLElement): HTMLElement {
  const strip = document.createElement('div');
  strip.style.cssText = 'position:fixed;top:0;left:0;overflow-x:auto';
  strip.style.width = host.style.width;
  host.before(strip);
  host.style.position = 'relative';
  host.style.marginLeft = '45%';
  strip.append(host);
  onTestFinished(() => strip.remove());
  return strip;
}

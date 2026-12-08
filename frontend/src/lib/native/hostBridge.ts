// The desktop shell's string message bridge: WebView2's `chrome.webview`
// on Windows, the `external` WKScriptMessageHandler on macOS and Linux.
// These are host channels, not `window.postMessage`, so they take no
// target origin.

interface HostBridgeWindow {
  chrome?: { webview?: { postMessage?: (message: string) => void } };
  webkit?: { messageHandlers?: { external?: { postMessage?: (message: string) => void } } };
}

/**
 * Posts one message to the shell's bridge and answers whether a bridge took
 * it. Each bridge method is called on its owning receiver: extracting it into
 * a function loses that receiver in production. A throw from the native
 * bridge propagates to the caller.
 */
export function postToHostBridge(message: string): boolean {
  if (typeof window === 'undefined') return false;
  const w = window as Window & HostBridgeWindow;
  const webview = w.chrome?.webview;
  if (typeof webview?.postMessage === 'function') {
    // oxlint-disable-next-line unicorn/require-post-message-target-origin -- WebView2 host channel, not window.postMessage
    webview.postMessage(message);
    return true;
  }
  const external = w.webkit?.messageHandlers?.external;
  if (typeof external?.postMessage === 'function') {
    // oxlint-disable-next-line unicorn/require-post-message-target-origin -- WKWebView script message handler, not window.postMessage
    external.postMessage(message);
    return true;
  }
  return false;
}

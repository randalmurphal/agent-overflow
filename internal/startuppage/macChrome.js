(function () {
  if (!document.body?.hasAttribute('data-ao-startup') || window !== top) return;
  document.body.classList.add('ao-mac');
  const host = window.webkit.messageHandlers.external;
  const eligible = e => e.target === document.body && e.clientY >= 4 && e.clientY < 52 &&
    e.clientX >= 5 && e.clientX <= window.innerWidth - 5 &&
    e.button === 0 && !e.ctrlKey && !e.metaKey && !e.altKey;
  let armed = false;
  const clear = () => { armed = false; };
  addEventListener('mousedown', e => { armed = eligible(e) && e.detail === 1; });
  addEventListener('pointermove', e => {
    if (!armed) return;
    clear();
    if (e.buttons & 1) host.postMessage('wails:drag');
  });
  for (const event of ['mouseup', 'pointercancel', 'blur']) addEventListener(event, clear);
  addEventListener('dblclick', e => {
    if (eligible(e)) host.postMessage('wails:drag:doubleclick');
  });
})();

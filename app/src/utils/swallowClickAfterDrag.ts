/**
 * Drops the click the browser makes out of the mouseup that ends a drag.
 *
 * That click goes to whatever the press and the release have in common. The press is on a resize
 * handle; the release is wherever the pointer ended up — the panel body once a dashboard panel has
 * snapped wider under it, or a neighbouring cell once a table column hits its width limit — so the
 * click lands on the panel, which in edit mode opens the editor. It is the tail of the resize, not a
 * request. Capture on the document runs before React's own listener sees it.
 */
export function swallowClickAfterDrag(): void {
  const swallow = (e: MouseEvent) => e.stopPropagation();
  document.addEventListener('click', swallow, { capture: true, once: true });
  // The click, when there is one, is dispatched with the mouseup. A release that makes none (outside
  // the window) must not leave this waiting for the next real click.
  setTimeout(() => document.removeEventListener('click', swallow, { capture: true }), 0);
}

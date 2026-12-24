// Only patch generated display fragments. Keep interactive nodes attached
// between pointerdown and click, including SVG nodes and tool disclosures.
export function fragment(html) {
  const template = document.createElement('template');
  template.innerHTML = html;
  return template.content.firstElementChild;
}

export function patch(node, next) {
  if (node.isEqualNode(next)) return;
  if (node.nodeName !== next.nodeName || node.namespaceURI !== next.namespaceURI) {
    node.replaceWith(next);
    return;
  }
  if (node.nodeType === Node.TEXT_NODE) {
    node.data = next.data;
    return;
  }
  if (node.matches('input,textarea')) return;
  for (const name of node.getAttributeNames()) {
    if (name !== 'open' && !next.hasAttribute(name)) node.removeAttribute(name);
  }
  for (const {name,value} of next.attributes) {
    if (name !== 'open' && node.getAttribute(name) !== value) node.setAttribute(name,value);
  }
  let child = node.firstChild;
  for (const fresh of Array.from(next.childNodes)) {
    if (!child) {
      node.append(fresh);
      continue;
    }
    const sibling = child.nextSibling;
    patch(child,fresh);
    child = sibling;
  }
  while (child) {
    const sibling = child.nextSibling;
    child.remove();
    child = sibling;
  }
}

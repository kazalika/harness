// Only patch generated display fragments. Keep interactive nodes attached
// between pointerdown and click, including SVG nodes and tool disclosures.
export function fragment(html) {
  const template = document.createElement('template');
  template.innerHTML = html;
  return template.content.firstElementChild;
}

export function patch(node, next) {
  // Positional patching can reuse a focused SVG group for a different role.
  const focused = node.matches?.('.canvas') ? node.querySelector('.node:focus') : null;
  const agent = focused?.dataset.agent;
  patchTree(node, next);
  if (agent && (!focused.isConnected || focused.dataset.agent !== agent)) {
    focused.blur();
    node.querySelector(`.node[data-agent="${CSS.escape(agent)}"]`)?.focus({preventScroll:true});
  }
}

function patchTree(node, next) {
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
  // Markdown owns derived DOM and disclosure state. Preserve unchanged source
  // across SSE patches, and insert fresh placeholders when the source changes.
  if (next.matches('.md-codeblock')) {
    if (node.matches('.md-codeblock') &&
        node.querySelector('.md-code-lang')?.textContent === next.querySelector('.md-code-lang').textContent &&
        node.querySelector('pre code')?.textContent === next.querySelector('pre code').textContent) return;
    node.replaceWith(next);
    return;
  }
  if (next.dataset?.mdPending === 'katex') {
    if (node.dataset?.tex !== next.dataset.tex) node.replaceWith(next);
    return;
  }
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
    patchTree(child,fresh);
    child = sibling;
  }
  while (child) {
    const sibling = child.nextSibling;
    child.remove();
    child = sibling;
  }
}

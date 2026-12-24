// The viewer owns all styling. Never adopt Mermaid markup, CSS, IDs or event bindings.
const svgNS = 'http://www.w3.org/2000/svg';
const tags = new Set('svg g path rect circle ellipse line polyline polygon text tspan defs marker clipPath title desc'.split(' '));
const geometry = new Set(('viewBox width height x y dx dy x1 y1 x2 y2 cx cy r rx ry d points transform ' +
  'stroke-width stroke-dasharray opacity fill-opacity stroke-opacity text-anchor dominant-baseline ' +
  'font-size font-weight markerWidth markerHeight refX refY orient markerUnits preserveAspectRatio').split(' '));
let serial = 0;

export function sanitizeSVG(source) {
  const root = new DOMParser().parseFromString(source, 'image/svg+xml').documentElement;
  if (root.localName !== 'svg' || root.querySelectorAll('*').length > 5000) throw Error('Invalid SVG');
  const prefix = 'md-ref-' + ++serial + '-';
  const ids = new Map();
  const ref = id => {
    if (!ids.has(id)) ids.set(id, prefix + ids.size);
    return ids.get(id);
  };
  function copy(node, depth) {
    if (depth > 64) throw Error('Deep SVG');
    const el = document.createElementNS(svgNS, node.localName);
    for (const {name, value} of node.attributes) {
      if (geometry.has(name) && /^[\w.,+%() -]+$/.test(value) && !/url|expression/i.test(value)) {
        el.setAttribute(name, value);
      } else if (name === 'id') {
        el.id = ref(value);
      } else if (/^(marker-start|marker-end|clip-path)$/.test(name)) {
        const match = value.match(/^url\(#([\w.-]+)\)$/);
        if (match) el.setAttribute(name, 'url(#' + ref(match[1]) + ')');
      } else if (/^(fill|stroke)$/.test(name) && /^(none|transparent|#[a-f\d]{3,8})$/i.test(value)) {
        el.setAttribute(name, value);
      } else if (name === 'class') {
        for (const cls of value.split(/\s+/)) {
          if (/^(node|edgeLabel|cluster|flowchart-link|actor|messageLine[01]|labelBox|note|edge-pattern-dotted)$/.test(cls)) {
            el.classList.add('md-' + cls);
          }
        }
      }
    }
    for (const child of node.childNodes) {
      if (child.nodeType === Node.TEXT_NODE) el.append(child.data);
      else if (child.namespaceURI === svgNS && tags.has(child.localName)) el.append(copy(child, depth + 1));
    }
    return el;
  }
  if (root.namespaceURI !== svgNS) throw Error('Missing SVG namespace');
  return copy(root, 0);
}

const theme = () => document.documentElement.dataset.theme;
const current = new WeakMap();
let queue = Promise.resolve();
let palette;
const cache = new Map();

async function diagram(stage, raw, mode) {
  const active = () => stage.isConnected && current.get(stage) === mode;
  if (!active()) return;
  const block = stage.closest('.md-codeblock');
  const toggle = block.querySelector('[data-action="md-view"]');
  const code = block.querySelector('pre');
  const fail = message => {
    stage.hidden = false;
    stage.textContent = message;
    toggle.disabled = true;
    code.hidden = false;
  };
  // Exclude configuration, interactive links, external resources and style directives
  // before Mermaid measures its temporary SVG in the live document.
  if (raw.length > 32768 || new TextEncoder().encode(raw).length > 32768 ||
      raw.split('\n').length > 120 || (raw.match(/--|==|\.->|->|:>|~~/g) || []).length > 120 ||
      (raw.match(/[;[(&{]/g) || []).length > 120) return fail('Схема слишком велика');
  if (/^\s*---|%%\s*\{|@|\b(?:click|style|classDef|linkStyle|href|links?|callback|image|icon|url|javascript|data)\s*[:(\s]|:\/\/|<\/?[a-z]|&\w+;|#(?:x[\da-f]+|\d+);/im.test(raw)) {
    return fail('Показан исходный код схемы');
  }
  try {
    const key = mode + '\n' + raw;
    let source = cache.get(key);
    if (!source) {
      const {default: mermaid} = await import('../vendor/mermaid/mermaid.esm.min.js');
      if (!active()) return;
      if (palette !== mode) {
        const dark = mode === 'dark';
        mermaid.initialize({
          startOnLoad: false, securityLevel: 'strict', suppressErrorRendering: true,
          htmlLabels: false, flowchart: {htmlLabels: false}, maxEdges: 120, maxTextSize: 32768,
          theme: 'base', themeVariables: {darkMode: dark, primaryColor: dark ? '#233458' : '#eaf0ff',
            lineColor: dark ? '#8aa8f5' : '#1d4ed8', fontFamily: 'system-ui'},
        });
        palette = mode;
      }
      const temp = document.createElement('div');
      temp.className = 'md-measure';
      document.body.append(temp);
      try {
        source = (await mermaid.render('mdchart' + ++serial, raw, temp)).svg;
      } finally {
        temp.remove();
      }
      if (source.length < 250000) {
        if (cache.size >= 16) cache.delete(cache.keys().next().value);
        cache.set(key, source);
      }
    }
    if (!active()) return;
    const svg = sanitizeSVG(source);
    if (svg.querySelectorAll('.md-node').length > 120) return fail('Схема слишком велика');
    const {width, height} = svg.viewBox.baseVal;
    if (width > 0 && height > 0) {
      svg.setAttribute('width', String(Math.min(width, 2400)));
      svg.removeAttribute('height');
    }
    stage.replaceChildren(svg);
    toggle.disabled = false;
    stage.hidden = toggle.dataset.source === 'true';
    code.hidden = !stage.hidden;
    toggle.textContent = stage.hidden ? 'Схема' : 'Код';
  } catch {
    if (active()) fail('Не удалось построить схему');
  }
}

function schedule(stage) {
  const mode = theme() || 'light';
  current.set(stage, mode);
  const raw = stage.closest('.md-codeblock').querySelector('code').textContent;
  queue = queue.then(() => diagram(stage, raw, mode)).catch(() => {});
}

async function math(el) {
  const tex = el.dataset.tex;
  if (new TextEncoder().encode(tex).length > 8192) return;
  try {
    await import('../vendor/katex/katex.min.js');
    if (!el.isConnected) return;
    const result = document.createElement('span');
    window.katex.render(tex, result, {displayMode: el.tagName === 'DIV', trust: false,
      throwOnError: false, strict: 'ignore', maxExpand: 200, maxSize: 20});
    el.replaceChildren(result);
    if (el.parentElement.matches(".md-codeblock") && el.previousElementSibling?.tagName === 'PRE') el.previousElementSibling.hidden = true;
  } catch {
    // Retain escaped TeX if the optional renderer is unavailable.
  }
}

export function enhanceMarkdown(root) {
  const pending = '[data-md-pending]';
  const process = el => {
    const kind = el.dataset.mdPending;
    delete el.dataset.mdPending;
    if (kind === 'katex') math(el);
    if (kind === 'mermaid') schedule(el);
  };
  if (root.matches?.(pending)) process(root);
  root.querySelectorAll(pending).forEach(process);
}

export function initMarkdownEnhancer() {
  const added = new Set();
  let frame;
  const observer = new MutationObserver(records => {
    for (const record of records) {
      for (const el of record.addedNodes) if (el.nodeType === 1) added.add(el);
    }
    if (!frame && added.size) frame = requestAnimationFrame(() => {
      frame = null;
      for (const node of added) if (node.isConnected) enhanceMarkdown(node);
      added.clear();
    });
  });
  for (const root of document.querySelectorAll('#main-stage, #peek')) {
    observer.observe(root, {childList: true, subtree: true});
    enhanceMarkdown(root);
    root.addEventListener('click', event => {
      const btn = event.target.closest('[data-action]');
      const block = btn?.closest('.md-codeblock');
      if (!block) return;
      if (btn.dataset.action === 'md-fold') {
        const folded = block.classList.toggle('md-folded');
        btn.setAttribute('aria-expanded', String(!folded));
        btn.textContent = folded ? `Развернуть (${btn.dataset.lines} строк)` : 'Свернуть';
      }
      if (btn.dataset.action === 'md-view') {
        const stage = block.querySelector('.md-mermaid-stage');
        stage.hidden = !stage.hidden;
        block.querySelector('pre').hidden = !stage.hidden;
        btn.dataset.source = String(stage.hidden);
        btn.textContent = stage.hidden ? 'Схема' : 'Код';
      }
    });
  }
  new MutationObserver(() => document.querySelectorAll('.md-mermaid-stage').forEach(schedule))
    .observe(document.documentElement, {attributes: true, attributeFilter: ['data-theme']});
}

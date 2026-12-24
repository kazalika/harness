// Strict XSS-safe Markdown & HTML escaping utilities (100% offline, progressive local rendering).
// Security invariant: every single byte of untrusted model/artifact text is passed through
// escapeHTML(&, <, >, ", ') BEFORE any structural formatting tags are constructed.

const HTML_ESCAPES = {
  '&': '&amp;',
  '<': '&lt;',
  '>': '&gt;',
  '"': '&quot;',
  "'": '&#39;',
};

export function escapeHTML(str) {
  return String(str ?? '').replace(/[&<>"']/g, (ch) => HTML_ESCAPES[ch]);
}

const FILE_ENTITIES = Object.fromEntries(Object.entries(HTML_ESCAPES).map(([ch, entity]) => [entity, ch]));

function mathSlot(tex, display, fenced = false) {
  const safe = escapeHTML(tex);
  if (tex.length > 8192 || new TextEncoder().encode(tex).length > 8192) {
    if (fenced) return '';
    return display ? literalFence(safe) : safe;
  }
  const tag = display ? 'div' : 'span';
  return `<${tag} class="md-math-${display ? 'block' : 'inline'}" data-md-pending="katex" data-tex="${safe}">${safe}</${tag}>`;
}

function formatInlineSafe(rawLine) {
  const codeTokens = [];
  const urls = [];
  const files = [];

  // Both inputs are already HTML-escaped. Restore only our own entities for
  // path decoding, then escape the decoded value for the data attribute.
  function fileChip(url, label = '') {
    const ref = url.match(/^file:\/\/(\/[^#]+?)(?:#L(\d+)(?:-L?(\d+))?)?$/);
    if (!ref) return null;
    let path;
    try {
      path = decodeURIComponent(ref[1].replace(/&(?:amp|lt|gt|quot|#39);/g, e => FILE_ENTITIES[e]));
    } catch {
      return null;
    }
    if (path.includes('\0')) return null;
    const start = Number(ref[2]) || 1;
    const end = Math.max(start, Number(ref[3]) || start);
    if (!Number.isSafeInteger(end)) return null;
    const range = ref[2] ? ':' + start + (end > start ? '-' + end : '') : '';
    const text = label.trim() || escapeHTML(path.split('/').pop()) + range;
    files.push(`<button type="button" data-action="peek" class="file-chip" data-path="${escapeHTML(path)}" data-start="${ref[2] ? start : ''}" data-end="${end}">§ ${text}</button>`);
    return '\u0000FILE' + (files.length - 1) + '\u0000';
  }

  // Only a complete file URI is interactive inside inline code.
  const tokenized = String(rawLine).replace(/\u0000/g, '�').replace(/`([^`\n]+)`/g, (_, codeBody) => {
    const escaped = escapeHTML(codeBody);
    if (/^file:\/\/\/\S+$/.test(codeBody)) {
      const chip = fileChip(escaped);
      if (chip) return chip;
    }
    codeTokens.push(`<code class="md-inline">${escaped}</code>`);
    return '\u0000ICODE' + (codeTokens.length - 1) + '\u0000';
  }).replace(/(?<![\p{L}\d_\\/$:])\$(?![\s$`/\d])([^$\0`\n]+?)(?<![\s\\])\$(?![\w$/])/gu,
    (match, tex) => {
      // Keep shell variables, paths and prose literal.
      if (/^(?:[A-Z_][A-Z_0-9]+(?:\b|\/)|[A-Za-z_]\w*\/\w{2,})/.test(tex) || /(?:\.\/|:\/|\/\w+\/)/.test(tex) ||
          !/^(?:[\p{L}]|.*[\\^_+=*<>/-].*)$/u.test(tex)) return match;
      codeTokens.push(mathSlot(tex, false));
      return '\u0000ICODE' + (codeTokens.length - 1) + '\u0000';
    });

  let safe = escapeHTML(tokenized);
  safe = safe.replace(/\[([^\]\n]*)\]\((file:\/\/\/[^\s)\0]+)\)|(?<![\w/:])(file:\/\/\/[^\s)\]\0]+)/g,
    (match, label, link, bare) => {
      if (link) return fileChip(link, label) ?? match;
      const suffix = bare.match(/[.,;:!?]+$/)?.[0] || '';
      const chip = fileChip(bare.slice(0, bare.length - suffix.length));
      return chip ? chip + suffix : match;
    });

  // 3. Safe HTTP(S)-only links: [label](https://...)
  safe = safe.replace(/\[([^\]]+)\]\((https?:\/\/[^\u0000\s)<>"']+)\)/g, (_, label, url) => {
    const idx = urls.push(url) - 1;
    return `<a href="\u0000URL${idx}\u0000" target="_blank" rel="noopener noreferrer">${label}</a>`;
  });

  // 4. Bold (**text**) and Italic (*text*)
  safe = safe.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
  safe = safe.replace(/(^|[\s(])\*([^*\n]+)\*(?=[\s).,!?:;]|$)/g, '$1<em>$2</em>');

  // Labels may themselves contain inline code tokens.
  safe = safe.replace(/\u0000FILE(\d+)\u0000/g, (_,idx)=>files[idx]);
  safe = safe.replace(/\u0000ICODE(\d+)\u0000/g, (_, idxStr) => {
    return codeTokens[Number(idxStr)] || '';
  });

  // Restore escaped URLs last so inline formatting never inserts markup in attributes.
  return safe.replace(/\u0000URL(\d+)\u0000/g, (_, idx) => urls[idx]);
}

function tableCells(line) {
  const cells = [];
  let cell = '';
  let separated = false;
  const row = line.trim();
  for (let i = 0; i < row.length; i++) {
    if (row[i] === '\\' && i + 1 < row.length) {
      if (row[i + 1] !== '|') cell += '\\';
      cell += row[++i];
    } else if (row[i] === '|') {
      separated = true;
      if (i > 0) cells.push(cell.trim());
      cell = '';
    } else {
      cell += row[i];
    }
  }
  if (cell) cells.push(cell.trim());
  return separated ? cells : null;
}

function tableColumns(line) {
  const cells = tableCells(line);
  if (!cells?.length || !cells.every(cell => /^:?-+:?$/.test(cell))) return null;
  return cells.map(cell => {
    if (cell.startsWith(':')) return cell.endsWith(':') ? 'md-center' : 'md-left';
    return cell.endsWith(':') ? 'md-right' : '';
  });
}

function tableRow(cells, columns, header = false) {
  const tag = header ? 'th' : 'td';
  const scope = header ? ' scope="col"' : '';
  const content = columns.map((align, i) => {
    const cls = align ? ` class="${align}"` : '';
    return `<${tag}${scope}${cls}>${formatInlineSafe(cells[i] ?? '')}</${tag}>`;
  });
  return `<tr>${content.join('')}</tr>`;
}

function renderMarkdownSegment(text) {
  const lines = text.split('\n');
  const out = [];
  let inUL = false;
  let inOL = false;
  let inQuote = false;
  let paraBuf = [];

  const flushPara = () => {
    if (paraBuf.length > 0) {
      out.push(`<p>${paraBuf.join('<br>')}</p>`);
      paraBuf = [];
    }
  };
  const closeLists = () => {
    if (inUL) {
      out.push('</ul>');
      inUL = false;
    }
    if (inOL) {
      out.push('</ol>');
      inOL = false;
    }
    if (inQuote) {
      out.push('</blockquote>');
      inQuote = false;
    }
  };

  for (let i = 0; i < lines.length; i++) {
    const rawLine = lines[i];
    const trimmed = rawLine.trim();

    if (trimmed === '') {
      flushPara();
      closeLists();
      continue;
    }

    if (trimmed.startsWith('$$')) {
      let end = i;
      if (trimmed.length < 4 || !trimmed.endsWith('$$')) {
        end++;
        while (end < lines.length && !lines[end].trimEnd().endsWith('$$')) end++;
      }
      if (end < lines.length) {
        flushPara();
        closeLists();
        out.push(mathSlot(lines.slice(i, end + 1).join('\n').trim().slice(2, -2).trim(), true));
        i = end;
        continue;
      }
    }

    if (trimmed.includes('|') && lines[i + 1]?.includes('-')) {
      const columns = tableColumns(lines[i + 1]);
      const header = columns && tableCells(trimmed);
      if (columns && header?.length === columns.length) {
        flushPara();
        closeLists();
        out.push('<div class="md-table-wrap"><table><thead>',
          tableRow(header, columns, true), '</thead><tbody>');
        i++;
        while (i + 1 < lines.length) {
          const cells = tableCells(lines[i + 1]);
          if (!cells?.length) break;
          out.push(tableRow(cells, columns));
          i++;
        }
        out.push('</tbody></table></div>');
        continue;
      }
    }

    // Horizontal rule
    if (/^(-{3,}|\*{3,}|_{3,})$/.test(trimmed)) {
      flushPara();
      closeLists();
      out.push('<hr class="md-hr">');
      continue;
    }

    // Headings (# .. ####)
    const hMatch = rawLine.match(/^\s*(#{1,4})\s+(.+)$/);
    if (hMatch) {
      flushPara();
      closeLists();
      const level = hMatch[1].length;
      out.push(`<h${level} class="md-h${level}">${formatInlineSafe(hMatch[2].trim())}</h${level}>`);
      continue;
    }

    // Blockquote (> ...)
    const qMatch = rawLine.match(/^\s*>\s?(.*)$/);
    if (qMatch) {
      flushPara();
      if (inUL) { out.push('</ul>'); inUL = false; }
      if (inOL) { out.push('</ol>'); inOL = false; }
      if (!inQuote) {
        out.push('<blockquote class="md-quote">');
        inQuote = true;
      }
      out.push(`<div>${formatInlineSafe(qMatch[1])}</div>`);
      continue;
    }

    // Unordered list (- or *)
    const ulMatch = rawLine.match(/^\s*[-*+]\s+(.+)$/);
    if (ulMatch) {
      flushPara();
      if (inOL) { out.push('</ol>'); inOL = false; }
      if (inQuote) { out.push('</blockquote>'); inQuote = false; }
      if (!inUL) {
        out.push('<ul class="md-ul">');
        inUL = true;
      }
      out.push(`<li>${formatInlineSafe(ulMatch[1])}</li>`);
      continue;
    }

    // Ordered list (1. ...)
    const olMatch = rawLine.match(/^\s*\d+\.\s+(.+)$/);
    if (olMatch) {
      flushPara();
      if (inUL) { out.push('</ul>'); inUL = false; }
      if (inQuote) { out.push('</blockquote>'); inQuote = false; }
      if (!inOL) {
        out.push('<ol class="md-ol">');
        inOL = true;
      }
      out.push(`<li>${formatInlineSafe(olMatch[1])}</li>`);
      continue;
    }

    closeLists();
    paraBuf.push(formatInlineSafe(rawLine));
  }

  flushPara();
  closeLists();
  return out.join('\n');
}

const literalFence = code => `<pre><code>${code}</code></pre>`;
const displayMath = raw => mathSlot(raw, true, true);
const fenceRenderers = new Map([
  ['math', displayMath], ['latex', displayMath],
  ['mermaid', () => '<div class="md-mermaid-stage" data-md-pending="mermaid" hidden></div>'],
]);

function renderFence(language, lines, streaming) {
  const label = escapeHTML(language || 'code') + (streaming ? ' · поток…' : '');
  const lang = language.toLowerCase();
  const render = !streaming && fenceRenderers.get(lang);
  const diagram = render && lang === 'mermaid';
  const raw = lines.join('\n');
  const fold = !streaming && lines.length > 30;
  return `<div class="md-codeblock${diagram ? ' md-mermaid' : ''}${fold ? ' md-folded' : ''}"><div class="md-code-header">` +
    `<span class="md-code-lang">${label}</span>` +
    (diagram ? '<button type="button" class="btn-ghost btn-xs" data-action="md-view" disabled>Схема / Код</button>' : '') +
    (fold ? `<button type="button" class="btn-ghost btn-xs" data-action="md-fold" aria-expanded="false" data-lines="${lines.length}">Развернуть (${lines.length} строк)</button>` : '') +
    '<button type="button" class="btn-ghost btn-xs" data-action="copy-code">Копировать</button></div>' +
    literalFence(escapeHTML(raw)) + (render ? render(raw) : '') + '</div>';
}

export function renderMarkdown(rawInput) {
  const normalized = String(rawInput ?? '').replace(/\r\n/g, '\n').replace(/\r/g, '\n');
  if (!normalized.trim()) {
    return '';
  }

  const lines = normalized.split('\n');
  const htmlParts = [];
  let inFence = false;
  let fenceMarker = '```';
  let fenceLang = '';
  let codeLines = [];
  let mdLines = [];

  const flushMarkdown = () => {
    if (mdLines.length > 0) {
      const rendered = renderMarkdownSegment(mdLines.join('\n'));
      if (rendered) htmlParts.push(rendered);
      mdLines = [];
    }
  };

  for (const line of lines) {
    if (!inFence) {
      const openMatch = line.match(/^\s*(`{3,}|~{3,})\s*([A-Za-z0-9_+-]*)\s*$/);
      if (openMatch) {
        flushMarkdown();
        inFence = true;
        fenceMarker = openMatch[1];
        fenceLang = openMatch[2] || 'text';
        codeLines = [];
        continue;
      }
      mdLines.push(line);
    } else {
      const closeTrim = line.trim();
      if (closeTrim.startsWith(fenceMarker[0].repeat(fenceMarker.length)) && [...closeTrim].every(c => c === fenceMarker[0])) {
        htmlParts.push(renderFence(fenceLang, codeLines, false));
        inFence = false;
        codeLines = [];
        continue;
      }
      codeLines.push(line);
    }
  }

  if (inFence) {
    htmlParts.push(renderFence(fenceLang, codeLines, true));
  } else {
    flushMarkdown();
  }

  return htmlParts.join('\n');
}

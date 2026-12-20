// Strict XSS-safe Markdown & HTML escaping utilities (100% offline, zero dependencies).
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

function formatInlineSafe(rawLine) {
  const codeTokens = [];
  const urls = [];
  // 1. Extract inline `code` spans first so markdown markers inside code are untouched.
  const tokenized = String(rawLine).replace(/\u0000/g, '�').replace(/`([^`\n]+)`/g, (_, codeBody) => {
    const idx = codeTokens.length;
    codeTokens.push(`<code class="md-inline">${escapeHTML(codeBody)}</code>`);
    return `\u0000ICODE${idx}\u0000`;
  });

  // 2. Escape ALL HTML entities in the remaining text before inserting any tags.
  let safe = escapeHTML(tokenized);

  // 3. Safe HTTP(S)-only links: [label](https://...)
  safe = safe.replace(/\[([^\]]+)\]\((https?:\/\/[^\u0000\s)<>"']+)\)/g, (_, label, url) => {
    const idx = urls.push(url) - 1;
    return `<a href="\u0000URL${idx}\u0000" target="_blank" rel="noopener noreferrer">${label}</a>`;
  });

  // 4. Bold (**text**) and Italic (*text*)
  safe = safe.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
  safe = safe.replace(/(^|[\s(])\*([^*\n]+)\*(?=[\s).,!?:;]|$)/g, '$1<em>$2</em>');

  // 5. Restore already-escaped inline code spans.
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
      if (closeTrim.startsWith(fenceMarker[0].repeat(fenceMarker.length)) && /^[`~]+$/.test(closeTrim)) {
        const safeLang = escapeHTML(fenceLang || 'code');
        const safeCode = escapeHTML(codeLines.join('\n'));
        htmlParts.push(
          `<div class="md-codeblock">` +
            `<div class="md-code-header">` +
              `<span class="md-code-lang">${safeLang}</span>` +
              `<button type="button" class="btn-ghost btn-xs" data-action="copy-code">Копировать</button>` +
            `</div>` +
            `<pre><code>${safeCode}</code></pre>` +
          `</div>`
        );
        inFence = false;
        codeLines = [];
        continue;
      }
      codeLines.push(line);
    }
  }

  if (inFence) {
    // Unclosed fenced code block (common during live streaming!)
    const safeLang = escapeHTML(fenceLang || 'code');
    const safeCode = escapeHTML(codeLines.join('\n'));
    htmlParts.push(
      `<div class="md-codeblock">` +
        `<div class="md-code-header">` +
          `<span class="md-code-lang">${safeLang} · поток…</span>` +
          `<button type="button" class="btn-ghost btn-xs" data-action="copy-code">Копировать</button>` +
        `</div>` +
        `<pre><code>${safeCode}</code></pre>` +
      `</div>`
    );
  } else {
    flushMarkdown();
  }

  return htmlParts.join('\n');
}

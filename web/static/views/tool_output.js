import { escapeHTML } from '../markdown.js';
import { toast } from '../api.js';

const ANSI_OSC_RE = /\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;
const ANSI_CSI_RE = /\x1b\[[0-9;?]*[ -/]*[@-~]/g;
const ANSI_ESC_RE = /\x1b[@-Z\\-_]/g;

export function stripANSI(raw) {
  const s = String(raw ?? '');
  if (!s) return '';
  return s
    .replace(ANSI_OSC_RE, '')
    .replace(ANSI_CSI_RE, '')
    .replace(ANSI_ESC_RE, '')
    .replace(/\r\n/g, '\n')
    .replace(/\r/g, '\n');
}

export function mergeToolResult(prev, next) {
  if (!next || typeof next !== 'object') return prev || null;
  const hasNewOutput = typeof next.output === 'string' && next.output.length > 0;
  const merged = hasNewOutput
    ? {
        output: next.output,
        stream: next.stream || '',
        truncated: Boolean(next.truncated),
      }
    : { ...(prev || {}) };

  if (hasNewOutput) {
    if (next.exit_code !== undefined && next.exit_code !== null) {
      merged.exit_code = Number(next.exit_code);
    } else if (prev && prev.exit_code !== undefined && prev.exit_code !== null) {
      merged.exit_code = Number(prev.exit_code);
    }
  } else {
    if (next.stream) {
      merged.stream = next.stream;
    }
    if (next.exit_code !== undefined && next.exit_code !== null) {
      merged.exit_code = Number(next.exit_code);
    }
    if (typeof next.truncated === 'boolean') {
      merged.truncated = next.truncated;
    }
  }

  if (!merged.output && merged.exit_code == null) {
    return null;
  }
  return merged;
}

export function hasToolResult(tc) {
  return Boolean(tc && tc.result && (tc.result.output || tc.result.exit_code != null));
}

export function toolExitBadge(tc) {
  if (!hasToolResult(tc)) return '';
  const res = tc.result;
  if (res.exit_code != null) {
    const code = Number(res.exit_code);
    const ok = code === 0;
    return `<span class="tool-exit-badge ${ok ? 'is-ok' : 'is-err'}">exit ${escapeHTML(String(code))}</span>`;
  }
  return '';
}

export function renderToolResult(tc) {
  if (!hasToolResult(tc)) return '';
  const res = tc.result;
  const cleanOut = res.output ? stripANSI(res.output) : '';
  const streamLabel = !cleanOut ? 'Нет вывода' : res.stream === 'stderr' ? 'stderr' : 'Вывод';
  const badges = [`<span class="tool-stream-label">${streamLabel}</span>`];
  if (res.truncated) {
    badges.push(`<span class="tool-truncated-badge" title="Вывод усечён (начало + хвост) до 24 КиБ для экономии памяти">обрезано до 24 КиБ</span>`);
  }

  return `
    <div class="tool-output-box">
      <div class="tool-output-head">
        <span class="tool-output-badges">${badges.join('')}</span>
        ${cleanOut ? `<button type="button" class="btn btn-xs tool-copy-btn" data-action="copy-tool-output">Копировать</button>` : ''}
      </div>
      ${cleanOut ? `<pre class="tool-output-pre"><code>${escapeHTML(cleanOut)}</code></pre>` : ''}
    </div>
  `;
}

// Delegated copy handler scoped to tool output blocks (CSP-compliant, zero inline handlers).
document.addEventListener('click', async (e) => {
  const btn = e.target.closest?.('[data-action="copy-tool-output"]');
  if (!btn) return;
  e.preventDefault();
  e.stopPropagation();
  const box = btn.closest('.tool-output-box');
  const text = box?.querySelector('.tool-output-pre')?.textContent || '';
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    toast('Вывод инструмента скопирован');
  } catch {
    toast('Не удалось скопировать в буфер обмена');
  }
});

import {api, state, toast, providerNames} from './api.js';
import {escapeHTML} from './markdown.js';
import {saveDrafts} from './views/drafts.js';

const panel = document.getElementById('upgrade');
const badge = document.getElementById('version');
const action = name => panel.querySelector(`[data-upgrade="${name}"]`);
const progress = document.getElementById('upgrade-progress');
const cliRoot = document.getElementById('cli-providers');
const key = 'harness.hotView';
let status = {}, release = '', checking = false, reloading = false;

let cliProviders = [];
let cliLoading = false;
let cliLoadError = '';
let cliFetchInFlight = false;
let cliRefreshQueued = false;
let cliPollTimer = null;
let cliActivityDebounce = null;
const CLI_POLL_INTERVAL_MS = 750;
const cliLogs = new Map();
const cliErrors = new Map();
const cliDoneMsg = new Map();
const cliUpdating = new Set();

const originLabels = {
  standalone: 'standalone',
  homebrew: 'Homebrew',
  npm: 'npm',
  winget: 'winget',
  unknown: 'система',
};

function isUpgradeOpen() {
  return Boolean(panel && panel.matches(':popover-open'));
}

function cliProviderSignature(list) {
  return JSON.stringify((list || []).map((p) => [
    p.backend || '',
    Boolean(p.installed),
    p.current_version || '',
    p.origin || '',
    Boolean(p.can_auto_update),
    p.upgrade_hint || '',
    Number(p.active_turns || 0),
    Boolean(p.updating),
    p.resolved_path || '',
    p.binary_path || '',
  ]));
}

function stopCLIPolling() {
  if (cliPollTimer) {
    clearInterval(cliPollTimer);
    cliPollTimer = null;
  }
  if (cliActivityDebounce) {
    clearTimeout(cliActivityDebounce);
    cliActivityDebounce = null;
  }
}

function startCLIPolling() {
  if (!cliRoot || !isUpgradeOpen() || document.visibilityState !== 'visible') {
    stopCLIPolling();
    return;
  }
  if (cliPollTimer) return;
  cliPollTimer = setInterval(() => {
    if (!isUpgradeOpen() || document.visibilityState !== 'visible') {
      stopCLIPolling();
      return;
    }
    refreshCLIProviders({ silent: true });
  }, CLI_POLL_INTERVAL_MS);
}

export function notifyCLIActivity() {
  if (!cliRoot || !isUpgradeOpen()) return;
  if (cliActivityDebounce) return;
  cliActivityDebounce = setTimeout(() => {
    cliActivityDebounce = null;
    if (isUpgradeOpen()) refreshCLIProviders({ silent: true });
  }, 100);
}

export function previousView() {
  try {
    const saved = sessionStorage.getItem(key);
    sessionStorage.removeItem(key);
    return JSON.parse(saved);
  } catch { return null; }
}

export function syncUpgrade(next) {
  if (!next?.boot_id || reloading) return;
  if (status.boot_id && (status.boot_id !== next.boot_id ||
      status.build_id !== next.build_id || status.version !== next.version)) {
    reloading = true;
    saveDrafts();
    const id = state.tab === 'runs' ? state.activeRunId : state.activeChatId;
    const creating = state.tab === 'runs' ? state.creatingRun : state.creatingChat;
    try { sessionStorage.setItem(key, JSON.stringify({tab: state.tab, id, creating})); } catch {}
    location.reload();
    return;
  }
  status = {...status, upgrade_error: '', ...next};
  const phase = status.upgrade_state;
  const busy = phase !== 'idle';
  badge.hidden = false;
  badge.textContent = 'v' + status.version;
  badge.classList.toggle('available', Boolean(status.disk_newer || release || busy));
  document.getElementById('memory-build').textContent = `v${status.version} (${status.build_id})`;
  document.getElementById('disk-build').textContent = status.disk_version ?
    `v${status.disk_version} (${status.disk_build_id})` : 'Недоступно';
  action('disk').classList.toggle('btn-primary', status.disk_newer);
  action('github').hidden = !release || busy;
  action('github').textContent = `Обновить до v${release} на ходу`;
  action('check').disabled = checking || busy;
  action('disk').disabled = busy;
  action('force').hidden = phase !== 'draining';
  const messages = {
    downloading: 'Проверяем бинарник…',
    draining: `Ждём завершения активных ходов: ${status.active_turns}… ${status.actors.join(', ')}`,
    restarting: 'Перезапускаем демон…',
  };
  progress.textContent = status.upgrade_error || messages[phase] || (checking ? 'Проверяем релизы…' : '');
  badge.title = progress.textContent || 'Версия и обновление';
}

export async function refreshUpgrade() {
  try { syncUpgrade(await api('/api/system/status?brief=1')); } catch {}
}

function renderCLIRowActions(p, bk, busy, activeTurns) {
  if (p.installed && p.can_auto_update) {
    const disabled = busy || activeTurns > 0;
    const title = activeTurns > 0
      ? `Нельзя обновить во время активных ходов (${activeTurns})`
      : `Запустить ${bk} update`;
    return `
      <button type="button" class="btn btn-sm cli-update-btn" data-cli-update="${escapeHTML(bk)}" ${disabled ? 'disabled' : ''} title="${escapeHTML(title)}">
        ${busy ? 'Обновление…' : 'Обновить'}
      </button>
      ${activeTurns > 0 ? `<div class="cli-busy-note">Активных ходов: ${activeTurns} — дождитесь завершения</div>` : ''}
    `;
  }
  if (p.upgrade_hint) {
    return `
      <div class="cli-hint-row">
        <code>${escapeHTML(p.upgrade_hint)}</code>
        <button type="button" class="btn btn-xs" data-cli-copy="${escapeHTML(p.upgrade_hint)}" title="Скопировать команду обновления">Копировать</button>
      </div>
    `;
  }
  return '';
}

function syncCLIProvidersDOM() {
  if (!cliRoot) return;
  if (cliLoadError || cliProviders.length === 0) {
    renderCLIProviders();
    return;
  }
  const existingRows = Array.from(cliRoot.querySelectorAll('.cli-row[data-cli-backend]'));
  const sameBackends =
    existingRows.length === cliProviders.length &&
    existingRows.every((row, idx) => row.dataset.cliBackend === String(cliProviders[idx]?.backend || ''));
  if (!sameBackends) {
    renderCLIProviders();
    return;
  }

  for (let i = 0; i < cliProviders.length; i++) {
    const p = cliProviders[i];
    const row = existingRows[i];
    const bk = String(p.backend || '');
    const busy = cliUpdating.has(bk) || Boolean(p.updating);
    const activeTurns = Number(p.active_turns || 0);
    const originKey = String(p.origin || 'unknown');
    const originText = Object.hasOwn(originLabels, originKey) ? originLabels[originKey] : originKey;
    const verText = p.installed ? (p.current_version || 'установлен') : 'не установлен';
    const pathTitle = p.resolved_path || p.binary_path || '';

    const badgeEl = row.querySelector('.cli-origin-badge');
    if (badgeEl) {
      const nextClass = `cli-origin-badge is-${originKey}`;
      if (badgeEl.className !== nextClass) badgeEl.className = nextClass;
      if (badgeEl.textContent !== originText) badgeEl.textContent = originText;
    }

    const verEl = row.querySelector('.cli-row-ver');
    if (verEl) {
      if (verEl.textContent !== verText) verEl.textContent = verText;
      if (verEl.title !== pathTitle) verEl.title = pathTitle;
    }

    const actionsEl = row.querySelector('.cli-row-actions');
    if (actionsEl) {
      const nextActionsHTML = renderCLIRowActions(p, bk, busy, activeTurns).trim();
      if (actionsEl.innerHTML.trim() !== nextActionsHTML) {
        actionsEl.innerHTML = nextActionsHTML;
      }
    }
  }
}

function renderCLIProviders() {
  if (!cliRoot) return;
  const rowsHTML = cliLoadError
    ? `<div class="cli-update-err">${escapeHTML(cliLoadError)}</div>`
    : cliLoading && cliProviders.length === 0
      ? `<div class="cli-muted">Проверка установленных CLI…</div>`
      : cliProviders.map((p) => {
          const bk = String(p.backend || '');
          const label = providerNames[bk] || bk;
          const busy = cliUpdating.has(bk) || Boolean(p.updating);
          const activeTurns = Number(p.active_turns || 0);
          const originKey = String(p.origin || 'unknown');
          const originText = Object.hasOwn(originLabels, originKey) ? originLabels[originKey] : originKey;
          const verText = p.installed ? (p.current_version || 'установлен') : 'не установлен';
          const pathTitle = p.resolved_path || p.binary_path || '';
          const logs = cliLogs.get(bk) || [];
          const errMsg = cliErrors.get(bk) || '';
          const doneMsg = cliDoneMsg.get(bk) || '';
          const controlHTML = renderCLIRowActions(p, bk, busy, activeTurns);

          return `
            <div class="cli-row" data-cli-backend="${escapeHTML(bk)}">
              <div class="cli-row-top">
                <span class="cli-row-name"><strong>${escapeHTML(bk)}</strong> <small>${escapeHTML(label)}</small></span>
                <span class="cli-origin-badge is-${escapeHTML(originKey)}">${escapeHTML(originText)}</span>
              </div>
              <div class="cli-row-ver" title="${escapeHTML(pathTitle)}">${escapeHTML(verText)}</div>
              <div class="cli-row-actions">${controlHTML}</div>
              ${doneMsg ? `<div class="cli-update-ok">${escapeHTML(doneMsg)}</div>` : ''}
              ${errMsg ? `<div class="cli-update-err">${escapeHTML(errMsg)}</div>` : ''}
              ${logs.length > 0 ? `<pre class="cli-update-log">${escapeHTML(logs.join('\n'))}</pre>` : ''}
            </div>
          `;
        }).join('');

  cliRoot.innerHTML = `
    <div class="cli-sec-head">
      <strong>CLI провайдеров</strong>
      <button type="button" class="cli-icon-btn" data-cli-refresh title="Проверить версии CLI" ${cliLoading ? 'disabled' : ''}>↻</button>
    </div>
    ${rowsHTML || '<div class="cli-muted">Провайдеры не найдены</div>'}
  `;

  // Auto-scroll active logs to the newest line.
  for (const pre of cliRoot.querySelectorAll('.cli-update-log')) {
    pre.scrollTop = pre.scrollHeight;
  }
}

export async function refreshCLIProviders({ silent = false } = {}) {
  if (!cliRoot) return;
  if (cliFetchInFlight) {
    cliRefreshQueued = true;
    return;
  }
  cliFetchInFlight = true;
  const prevSig = cliProviderSignature(cliProviders);
  const hadError = Boolean(cliLoadError);
  const useSilent = silent && cliProviders.length > 0 && !hadError;

  if (!useSilent) {
    cliLoading = true;
    cliLoadError = '';
    if (cliProviders.length === 0) {
      renderCLIProviders();
    } else {
      const btn = cliRoot.querySelector('[data-cli-refresh]');
      if (btn) btn.disabled = true;
    }
  }

  try {
    const data = await api('/api/system/cli');
    const nextProviders = Array.isArray(data?.providers) ? data.providers : [];
    const nextSig = cliProviderSignature(nextProviders);
    cliProviders = nextProviders;
    cliLoadError = '';
    if (!useSilent) cliLoading = false;
    if (useSilent) {
      if (nextSig !== prevSig) {
        syncCLIProvidersDOM();
      }
    } else if (cliUpdating.size > 0 && !hadError) {
      syncCLIProvidersDOM();
    } else {
      renderCLIProviders();
    }
  } catch (err) {
    if (!useSilent) {
      cliLoading = false;
      cliLoadError = err.message || 'Не удалось получить статус CLI';
      renderCLIProviders();
    }
  } finally {
    cliFetchInFlight = false;
    if (!useSilent) {
      cliLoading = false;
      const btn = cliRoot.querySelector('[data-cli-refresh]');
      if (btn) btn.disabled = false;
    }
    if (cliRefreshQueued) {
      cliRefreshQueued = false;
      if (isUpgradeOpen()) {
        refreshCLIProviders({ silent: true });
      }
    }
  }
}

async function runCLIUpdate(backend) {
  if (!backend || cliUpdating.has(backend)) return;
  cliUpdating.add(backend);
  cliLogs.set(backend, [`Запуск ${backend} update…`]);
  cliErrors.delete(backend);
  cliDoneMsg.delete(backend);
  renderCLIProviders();

  try {
    const resp = await fetch(`/api/system/cli/${encodeURIComponent(backend)}/update`, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { Accept: 'text/event-stream' },
    });

    if (resp.status === 401) {
      window.location.reload();
      return;
    }

    if (!resp.ok) {
      let data = null;
      try { data = await resp.json(); } catch {}
      const msg = data?.error || `HTTP ${resp.status}`;
      cliLogs.delete(backend);
      cliErrors.set(backend, msg);
      if (resp.status === 409 && data && typeof data === 'object') {
        cliProviders = cliProviders.map((p) => {
          if (p.backend !== backend) return p;
          const next = { ...p, updating: false };
          if (typeof data.active_turns === 'number') {
            next.active_turns = data.active_turns;
          }
          if (data.info && typeof data.info === 'object') {
            Object.assign(next, data.info);
          }
          return next;
        });
      }
      cliUpdating.delete(backend);
      renderCLIProviders();
      toast(`Обновление ${backend}: ${msg}`);
      return;
    }

    const reader = resp.body?.getReader();
    if (!reader) {
      cliErrors.set(backend, 'Потоковое чтение ответа недоступно');
      return;
    }

    const decoder = new TextDecoder();
    let buf = '';
    const processFrame = (frame) => {
      let eventName = 'message';
      const dataLines = [];
      for (const rawLine of frame.split('\n')) {
        if (!rawLine || rawLine.startsWith(':')) continue;
        if (rawLine.startsWith('event:')) {
          eventName = rawLine.slice(6).trim();
        } else if (rawLine.startsWith('data:')) {
          dataLines.push(rawLine.slice(5).trim());
        }
      }
      if (!dataLines.length) return;
      let payload = null;
      try { payload = JSON.parse(dataLines.join('\n')); } catch { return; }
      if (eventName === 'log' && payload?.line) {
        const list = cliLogs.get(backend) || [];
        list.push(String(payload.line));
        if (list.length > 400) list.splice(0, list.length - 400);
        cliLogs.set(backend, list);
        const pre = cliRoot?.querySelector(`.cli-row[data-cli-backend="${CSS.escape(backend)}"] .cli-update-log`);
        if (pre) {
          pre.textContent = list.join('\n');
          pre.scrollTop = pre.scrollHeight;
        } else {
          renderCLIProviders();
        }
      } else if (eventName === 'done') {
        const ver = payload?.info?.current_version || '';
        cliDoneMsg.set(backend, ver ? `Обновлено: ${ver}` : 'Обновление завершено');
        if (payload?.info) {
          cliProviders = cliProviders.map((p) => (p.backend === backend ? { ...p, ...payload.info, updating: false } : p));
        }
        toast(`CLI ${backend} обновлён${ver ? `: ${ver}` : ''}`);
        renderCLIProviders();
      } else if (eventName === 'error') {
        const errText = payload?.error || 'Ошибка обновления CLI';
        cliErrors.set(backend, errText);
        toast(`Ошибка обновления ${backend}: ${errText}`);
        renderCLIProviders();
      }
    };

    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true }).replace(/\r\n/g, '\n');
      let splitIdx = buf.indexOf('\n\n');
      while (splitIdx !== -1) {
        const frame = buf.slice(0, splitIdx);
        buf = buf.slice(splitIdx + 2);
        processFrame(frame);
        splitIdx = buf.indexOf('\n\n');
      }
    }
    if (buf.trim()) processFrame(buf);
  } catch (err) {
    cliErrors.set(backend, err.message || 'Сетевая ошибка при обновлении CLI');
    toast(`Ошибка обновления ${backend}: ${err.message}`);
  } finally {
    cliUpdating.delete(backend);
    await refreshCLIProviders({ silent: true });
    if (cliErrors.has(backend) || cliDoneMsg.has(backend)) {
      renderCLIProviders();
    }
  }
}

panel.addEventListener('toggle', () => {
  if (isUpgradeOpen()) {
    refreshUpgrade();
    refreshCLIProviders();
    startCLIPolling();
  } else {
    stopCLIPolling();
  }
});
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible' && isUpgradeOpen()) {
    refreshCLIProviders({ silent: true });
    startCLIPolling();
  } else {
    stopCLIPolling();
  }
});
panel.addEventListener('click', async event => {
  const copyBtn = event.target.closest('[data-cli-copy]');
  if (copyBtn) {
    const cmd = copyBtn.dataset.cliCopy || '';
    if (cmd) {
      try {
        await navigator.clipboard?.writeText(cmd);
        toast('Команда скопирована');
      } catch {
        toast('Не удалось скопировать команду');
      }
    }
    return;
  }
  if (event.target.closest('[data-cli-refresh]')) {
    await refreshCLIProviders();
    return;
  }
  const cliUpdateBtn = event.target.closest('[data-cli-update]');
  if (cliUpdateBtn) {
    await runCLIUpdate(cliUpdateBtn.dataset.cliUpdate);
    return;
  }

  const mode = event.target.closest('[data-upgrade]')?.dataset.upgrade;
  if (!mode) return;
  try {
    if (mode === 'check') {
      checking = true;
      syncUpgrade(status);
      const result = await api('/api/system/upgrade/check');
      checking = false;
      release = result.update_available ? result.latest_version : '';
      syncUpgrade(result);
      if (!release && !result.upgrade_error) progress.textContent = 'Установлена актуальная версия';
      return;
    }
    saveDrafts();
    await api('/api/system/upgrade', {method:'POST', body:{
      mode: mode === 'github' ? mode : 'disk', force: mode === 'force',
      tag: mode === 'github' ? 'v' + release : 'latest',
    }});
  } catch (err) {
    checking = false;
    syncUpgrade({...status, upgrade_error: err.message});
  }
});

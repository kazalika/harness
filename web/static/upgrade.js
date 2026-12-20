import {api, state} from './api.js';
import {saveDrafts} from './views/drafts.js';

const panel = document.getElementById('upgrade');
const badge = document.getElementById('version');
const action = name => panel.querySelector(`[data-upgrade="${name}"]`);
const progress = document.getElementById('upgrade-progress');
const key = 'harness.hotView';
let status = {}, release = '', checking = false, reloading = false;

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

panel.addEventListener('toggle', () => {
  if (panel.matches(':popover-open')) refreshUpgrade();
});
panel.addEventListener('click', async event => {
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

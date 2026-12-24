import { escapeHTML } from './markdown.js';

export const effortNames = {low:'Низкое',medium:'Среднее',high:'Высокое',xhigh:'Максимальное'};
export const providerNames = { agy: 'Google Antigravity', codex: 'OpenAI Codex' };
export const accessNames = {
  'workspace-auto': 'Рабочая папка',
  'full-auto': 'Полный доступ',
  supervised: 'С подтверждением',
};

const state = {
  tab: 'chats', // 'chats' | 'runs' | 'library'
  system: null,
  catalog: { active_profile_set: '', profile_sets: {}, personas: [], skills: [], teams: [] },

  // Chats state
  chats: [],
  activeChatId: null,
  activeChat: null,
  chatEvents: [],
  chatGenerating: false,
  creatingChat: false,
  chatExplicitBackend: '',
  chatExplicitModel: '',

  // Runs state
  runs: [],
  mode: 'split',
  prevMode: 'split',
  activeRunId: null,
  activeRun: null,
  runEvents: [],
  hideRetiredRoles: false,
  runHasMore: false,
  runOldestSeq: 0,
  runLoadingMore: false,
  runPendingPermissions: [],
  runPendingQuestions: [],
  runPendingSeq: 0,
  runWindowStart: null,
  runArtifacts: [],
  selectedArtifactName: null,
  selectedArtifact: null,
  artifactRawMode: false,
  runAgentFilter: 'all', // 'all' | agent_id
  runMsgTarget: '',
  creatingRun: false,

  // Library state
  libraryKind: 'team', // 'persona' | 'skill' | 'team'
  selectedEntityId: null,
  creatingEntity: false,
  editorId: '',
  editorContent: '',
  validationResult: null,
};
async function api(path, options = {}) {
  const headers = { ...(options.headers || {}) };
  if (options.body && typeof options.body === 'object' && !(options.body instanceof FormData)) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(options.body);
  }
  const resp = await fetch(path, {
    credentials: 'same-origin',
    ...options,
    headers,
  });
  if (resp.status === 401) {
    window.location.reload();
    throw new Error('Сессия истекла');
  }
  const text = await resp.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { raw: text };
    }
  }
  if (!resp.ok) {
    const msg = (data && data.error) ? data.error : `HTTP ${resp.status}`;
    const err = new Error(msg);
    err.data = data;
    err.status = resp.status;
    throw err;
  }
  return data;
}

function toast(msg, durationMs = 2500) {
  const container = document.getElementById('toast-container');
  if (!container) return;
  const el = document.createElement('div');
  el.className = 'toast';
  el.textContent = msg;
  el.addEventListener('click', () => el.remove());
  container.appendChild(el);
  setTimeout(() => el.remove(), durationMs);
}

// Modern journals already contain objects. Decode legacy JSON strings once
// per event and let the cache go with the session history.
const payloads = new WeakMap();
function parsePayload(event) {
  const raw = event.payload;
  if (raw && typeof raw === 'object') return raw;
  if (!payloads.has(event)) {
    let value;
    try { value = raw && JSON.parse(raw); } catch { /* Malformed legacy payload. */ }
    payloads.set(event, value || {});
  }
  return payloads.get(event);
}

function formatDuration(ms) {
  const totalSec = Math.max(0, Math.floor((ms || 0) / 1000));
  const h = Math.floor(totalSec / 3600);
  const m = Math.floor((totalSec % 3600) / 60);
  const s = totalSec % 60;
  if (h > 0) {
    return `${h}ч ${String(m).padStart(2, '0')}м ${String(s).padStart(2, '0')}с`;
  }
  return `${m}м ${String(s).padStart(2, '0')}с`;
}

function normalizeAutonomyUI(raw) {
  const v = String(raw || '').trim().toLowerCase();
  if (v === 'full-access' || v === 'full-auto' || v === 'full' || v === 'yolo') return 'full-auto';
  if (v === 'workspace-auto' || v === 'auto') return 'workspace-auto';
  if (v === 'supervised' || v === 'interactive' || v === 'default') return 'supervised';
  if (v === 'mixed') return 'mixed';
  return 'workspace-auto';
}

function isFullAccess(raw) {
  return normalizeAutonomyUI(raw) === 'full-auto';
}

function formatAutonomyBadge(raw) {
  const norm = normalizeAutonomyUI(raw);
  return accessNames[norm] || 'По ролям';
}

export function statusLabel(value = 'idle') {
  const labels = {
    thinking: 'Думает',
    tool: 'Вызов инструмента',
    waiting_user: 'Ждёт ответа',
    waiting_permission: 'Ждёт разрешения',
    waiting_approval: 'Ждёт разрешения',
    hibernated: 'Спит',
    idle: 'Ожидает',
    paused: 'Пауза',
    paused_interrupted: 'Прерван',
    paused_quota: 'Пауза по квоте',
    wrapping_up: 'Завершение',
    running: 'В работе',
    in_progress: 'В работе',
    retired: 'Завершён',
    completed: 'Завершён',
    failed: 'Ошибка',
    stopped: 'Остановлен',
  };
  return Object.hasOwn(labels, value) ? labels[value] :
    value.replaceAll('_', ' ').replace(/^./, c => c.toUpperCase());
}

export function toolLabel(name) {
  const raw = String(name || '');
  const base = raw.replace(/^.*__/, '');
  const labels = {
    inspect_ui: 'Проверка интерфейса',
    go_test: 'Тесты Go',
    run_command: 'Команда терминала',
    team_send: 'Сообщение команде',
    team_ask_user: 'Вопрос пользователю',
    team_list_members: 'Состав команды',
    team_create_worktree: 'Изолированная ветка',
    team_complete_run: 'Завершение запуска',
    board_write_artifact: 'Запись артефакта',
    board_read_artifact: 'Чтение артефакта',
    meta_list_entities: 'Список сущностей',
    meta_get_entity: 'Чтение сущности',
    meta_upsert_entity: 'Сохранение сущности',
    meta_delete_entity: 'Удаление сущности',
    meta_validate: 'Проверка конфигурации',
    run_start: 'Запуск команды',
    run_list: 'Список запусков',
    run_inspect: 'Осмотр запуска',
    run_read_artifact: 'Чтение артефакта запуска',
    run_send: 'Сообщение запуску',
    run_control: 'Управление запуском',
    run_wait: 'Ожидание запуска',
  };
  return Object.hasOwn(labels, base) ? labels[base] : raw;
}

function getSystemDefaultAutonomy() {
  return normalizeAutonomyUI(
    (state.system && state.system.default_autonomy) ||
    (state.catalog && state.catalog.default_autonomy) ||
    'workspace-auto'
  );
}

function getActiveProfileTiers() {
  const psName = (state.system && state.system.active_profile_set) || state.catalog.active_profile_set;
  const sets = (state.system && state.system.profile_sets) || state.catalog.profile_sets || {};
  return sets[psName] || {};
}

function getAllAvailableModels() {
  const models = (state.system && state.system.models) || [];
  if (models.length > 0) return models;
  return [
    { id: 'Gemini 4 Carbon', display_name: 'Gemini 4 Carbon', backend: 'agy' },
    { id: 'Gemini 4 Neon', display_name: 'Gemini 4 Neon', backend: 'agy' },
    { id: 'Gemini 4 Hydrogen', display_name: 'Gemini 4 Hydrogen', backend: 'agy' },
    { id: 'gpt-6.3-astra', display_name: 'GPT-6.3-Astra', backend: 'codex' },
    { id: 'gpt-6.2-sol', display_name: 'GPT-6.2-Sol', backend: 'codex' },
    { id: 'gpt-6-luna', display_name: 'GPT-6-Luna', backend: 'codex' },
  ];
}

function getModelsForBackend(backend) {
  const b = String(backend || '').trim().toLowerCase();
  const byBackend = state.system && state.system.models_by_backend;
  let list = [];
  if (b && byBackend && Array.isArray(byBackend[b]) && byBackend[b].length > 0) {
    list = byBackend[b];
  } else {
    const all = getAllAvailableModels();
    list = b ? all.filter((m) => String(m.backend || '').toLowerCase() === b) : all;
  }
  if (b === 'agy') {
    const familyPresets = [
      { id: 'Gemini 4 Neon', display_name: 'Gemini 4 Neon', backend: 'agy' },
      { id: 'Gemini 4 Carbon', display_name: 'Gemini 4 Carbon', backend: 'agy' },
      { id: 'Gemini 4 Hydrogen', display_name: 'Gemini 4 Hydrogen', backend: 'agy' },
      { id: 'Claude Opus 5.5', display_name: 'Claude Opus 5.5', backend: 'agy' },
      { id: 'Claude Sonnet 5.5', display_name: 'Claude Sonnet 5.5', backend: 'agy' },
    ];
    const seen = new Set();
    const merged = [];
    for (const item of [...familyPresets, ...list]) {
      const key = String(item.id || '').toLowerCase();
      if (!key || seen.has(key)) continue;
      seen.add(key);
      merged.push(item);
    }
    return merged;
  }
  return list;
}

function defaultModelForBackend(backend) {
  const b = String(backend || '').trim().toLowerCase();
  const tiers = getActiveProfileTiers();
  for (const t of ['coder', 'frontier', 'reasoning', 'fast']) {
    if (tiers[t] && String(tiers[t].backend || '').toLowerCase() === b && tiers[t].model) {
      return tiers[t].model;
    }
  }
  const list = getModelsForBackend(b);
  if (list.length > 0) return list[0].id;
  return b === 'codex' ? 'gpt-6.3-astra' : 'Gemini 4 Neon';
}

function renderBackendModelOptionsHTML(backend, selectedModel) {
  const list = getModelsForBackend(backend);
  const sel = String(selectedModel || '').trim() || defaultModelForBackend(backend);
  const options = [];
  const hasSelected = list.some((m) => String(m.id) === sel);
  if (sel && !hasSelected) {
    options.push(`<option value="${escapeHTML(sel)}" selected>${escapeHTML(sel)}</option>`);
  }
  for (const m of list) {
    const id = String(m.id || '');
    const disp = String(m.display_name || id);
    const label = disp.toLowerCase() === id.toLowerCase() ? disp : `${disp} (${id})`;
    options.push(`<option value="${escapeHTML(id)}" ${id === sel ? 'selected' : ''}>${escapeHTML(label)}</option>`);
  }
  options.push(`<option value="__custom__">Другой ID модели…</option>`);
  return options.join('');
}

function isTerminalRunStatus(st) {
  return st === 'completed' || st === 'failed' || st === 'stopped';
}


export { state, api, toast, parsePayload, formatDuration, normalizeAutonomyUI, isFullAccess, formatAutonomyBadge, getSystemDefaultAutonomy, getActiveProfileTiers, getAllAvailableModels, getModelsForBackend, defaultModelForBackend, renderBackendModelOptionsHTML, isTerminalRunStatus };

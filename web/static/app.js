import {fragment, patch} from './views/patch.js';
import {syncUpgrade, refreshUpgrade, previousView} from './upgrade.js';
import {contextField, contextPaths, workspacePaths} from './views/context.js';
import {roleMetrics} from './views/metrics.js';
import {saveDrafts, restoreDrafts, draftTarget, submitted} from './views/drafts.js';
import {attachFeed, follow, isFollowing, scheduleFeed} from './views/stream.js';
import {picker, replaceOptions, setPickerValue} from './views/picker.js';
import { sessions, sessionCode, indicator, bindCommands } from './views/navigation.js';
import { escapeHTML, renderMarkdown } from './markdown.js';
import { state, effortNames, api, toast, parsePayload, formatDuration, normalizeAutonomyUI, formatAutonomyBadge, getSystemDefaultAutonomy, getActiveProfileTiers, defaultModelForBackend, renderBackendModelOptionsHTML, isTerminalRunStatus } from './api.js';
import { renderCreateChatForm, renderActiveChatView, updateChatTurn } from './views/chat.js';
import { renderRunFeed } from './views/runs.js';
import { schedulePreview, getLibraryList, selectLibraryEntity, starterTemplateForKind, renderLibraryView, kindMeta } from './views/library.js';

import { graph, teamSheet } from './graph.js';
import { icon } from './icons.js';
import { builder, roleCard, models, overrides } from './views/role_builder.js';

import {renderQuotas} from './views/quotas.js';
import {stored, remember} from './views/appearance.js';
import {splitter} from './views/panels.js';
import {closePeek} from './views/peek.js';

const quotaButton = document.querySelector('#btn-refresh-quota');
const quotaStatus = document.querySelector('#quota-status');
let quotaTimer;
let quotaMinutes = 0;
let lastQuotaAttempt = null;
state.traffic=new Map();
let globalES = null;
let chatES = null;
let runES = null;

function closeSessionStreams() {
  chatES?.close();
  runES?.close();
  chatES = runES = null;
}

const unattendedHint = 'Автономный режим (для ночных запусков): внешние запросы разрешений отклоняются автоматически, агенты принимают решения без ожидания вашего ответа.';

let refreshDebounceId = null;

// --- Bootstrap & Global Sync ---

async function init() {
  bindTopbarEvents();
  bindDelegatedEvents();
  bindCommands({
    openRun: selectRun,
    openChat: selectChat,
    async openFile(id, name) {
      if (state.activeRunId !== id || state.tab !== 'runs' || state.creatingRun) await selectRun(id);
      if (state.activeRun?.id === id && state.tab === 'runs') openArtifact(name);
    }
  });

  await Promise.all([
    loadSystemStatus(),
    loadCatalog(),
    loadChatsList(),
    loadRunsList(),
  ]);

  setQuotaInterval(stored('quota.auto'));
  document.addEventListener('visibilitychange', scheduleQuota);
  syncUpgrade(state.system);
  const view = previousView();
  if (view?.tab === 'library') {
    state.tab = 'library';
    renderAll();
  } else if (view?.creating && ['chats', 'runs'].includes(view.tab)) {
    state.tab = state.sidebarTab = view.tab;
    state.creatingChat = view.tab === 'chats';
    state.creatingRun = view.tab === 'runs';
    renderAll();
  } else if (view?.tab === 'chats' && state.chats.some(c => c.id === view.id)) {
    await selectChat(view.id);
  } else if (view?.tab === 'runs' && state.runs.some(r => r.id === view.id)) {
    await selectRun(view.id);
  } else if (state.runs.length) {
    await selectRun(state.runs[0].id);
  } else if (state.chats.length > 0) {
    await selectChat(state.chats[0].id);
  } else {
    state.creatingChat = true;
    renderAll();
  }

  connectGlobalSSE();
  setInterval(refreshUpgrade, 30000);
  setInterval(tickRunTimer, 1000);
}

function quotaWarning(system) {
  return Object.keys(system.quota_errors || {}).map(name =>
    system.quotas?.[name] ? `Прошлый срез для ${name}` : `Нет данных для ${name}`
  ).join(' · ');
}

async function loadSystemStatus() {
  try {
    state.system = await api('/api/system/status');
    const warning = quotaWarning(state.system);
    if (warning) {
      quotaStatus.classList.add('warn');
      quotaStatus.textContent = warning;
    }
    renderTopbar();
  } catch (err) {
    toast(`Ошибка статуса: ${err.message}`);
  }
}

function setQuotaInterval(value) {
  quotaMinutes = ['5', '15'].includes(value) ? Number(value) : 0;
  for (const button of document.querySelectorAll('[data-action="quota-auto"]')) {
    button.setAttribute('aria-pressed', Number(button.dataset.minutes) === quotaMinutes);
  }
  document.querySelector('.quotas').title = 'Квоты подписок' +
    (quotaMinutes ? ` · Автообновление каждые ${quotaMinutes} мин` : '');
  scheduleQuota();
}

function scheduleQuota() {
  clearTimeout(quotaTimer);
  if (!quotaMinutes || document.visibilityState !== 'visible' || quotaButton.disabled) return;
  const delay = lastQuotaAttempt === null ? 0 : lastQuotaAttempt + quotaMinutes * 60000 - Date.now();
  if (delay > 0) quotaTimer = setTimeout(scheduleQuota, delay);
  else refreshQuota(true);
}

async function refreshQuota(automatic = false) {
  if (quotaButton.disabled) return;
  clearTimeout(quotaTimer);
  // Anchor the interval to request start, including failed attempts.
  lastQuotaAttempt = Date.now();
  quotaButton.disabled = true;
  quotaButton.dataset.state = 'loading';
  quotaButton.title = 'Обновление лимитов подписок';
  quotaStatus.classList.remove('warn');
  quotaStatus.textContent = 'Обновляем…';

  const started = performance.now();
  const duration = 640;
  const spin = !automatic && matchMedia('(prefers-reduced-motion: no-preference)').matches
    ? quotaButton.firstElementChild.animate(
        [{ transform: 'rotate(0deg)' }, { transform: 'rotate(360deg)' }],
        { duration, iterations: Infinity })
    : null;

  let error = null;
  try {
    const data = await api('/api/system/status?quotas=1&refresh=1');
    const quotas = {...state.system?.quotas, ...data.quotas};
    state.system = {...state.system, quota: data.quota ?? state.system?.quota, quotas, quota_errors: data.quota_errors};
    renderQuotas(state.system);
    const warning = quotaWarning(state.system);
    if (warning) error = new Error(warning);
    else if (!Object.keys(quotas).length) error = new Error('Нет данных о квотах');
  } catch (err) {
    error = err;
  }

  // Finish the current revolution, including one full turn for instant responses.
  if (spin && spin.playState !== 'idle') {
    const turns = Math.max(1, Math.ceil(spin.currentTime / duration));
    spin.effect.updateTiming({ iterations: turns });
    await spin.finished.catch(() => {}); // Cancellation also releases the button.
  } else if (!automatic) {
    const remaining = 400 - (performance.now() - started);
    if (remaining > 0) await new Promise(resolve => setTimeout(resolve, remaining));
  }

  quotaButton.disabled = false;
  quotaButton.dataset.state = error ? 'error' : 'success';

  quotaStatus.classList.toggle('warn', !!error);
  quotaStatus.textContent = error ? error.message : '✓ Обновлено '+new Date().toTimeString().slice(0,8);
  quotaButton.title = error ? `Ошибка обновления: ${error.message}. Повторить` : 'Обновить квоты';
  scheduleQuota();
}

async function loadCatalog() {
  try {
    const data = await api('/api/catalog');
    state.catalog = {
      active_profile_set: data.active_profile_set || '',
      default_autonomy: data.default_autonomy || 'workspace-auto',
      profile_sets: data.profile_sets || {},
      personas: data.personas || [],
      skills: data.skills || [],
      teams: data.teams || [],
    };
    renderTopbar();
  } catch (err) {
    toast(`Ошибка каталога: ${err.message}`);
  }
}

async function loadChatsList() {
  try {
    state.chats = (await api('/api/chats')) || [];
  } catch (err) {
    toast(`Ошибка загрузки чатов: ${err.message}`);
  }
}

async function loadRunsList() {
  try {
    state.runs = (await api('/api/runs')) || [];
  } catch (err) {
    toast(`Ошибка загрузки запусков: ${err.message}`);
  }
}

function connectGlobalSSE() {
  if (globalES) globalES.close();
  const badge = document.getElementById('conn-badge');
  globalES = new EventSource('/api/events');
  globalES.onopen = () => {
    refreshUpgrade();
    if (badge) {
      badge.title = 'Подключено к локальному демону';
      badge.className = 'conn-badge conn-live';
    }
  };
  globalES.onerror = () => {
    if (badge) {
      badge.title = 'Переподключение к локальному демону…';
      badge.className = 'conn-badge conn-offline';
    }
  };
  globalES.onmessage = (e) => {
    let ev = null;
    try { ev = JSON.parse(e.data); } catch { return; }
    if (!ev) return;
    if (ev.type === 'daemon_upgrade_status') return syncUpgrade(ev.payload);

    if (ev.type==='artifact_updated') chatBoards.delete(ev.target_id);
    if (ev.scope==='run' && ['message_queued','message_delivered','turn_completed','turn_cancelled_or_failed'].includes(ev.type) && state.tab==='chats') {
      const card=document.querySelector(`[data-spawned-run="${CSS.escape(ev.target_id)}"]`);
      const run=state.runs.find(r=>r.id===ev.target_id);
      if (card && run) {
        const recent=state.traffic.get(run.id)||[];
        recent.push(ev);
        state.traffic.set(run.id,recent);
        card.querySelector('.mini-sheet').innerHTML=teamSheet(state.catalog.teams.find(t=>t.id===run.team_id),run,recent,null,true);
      }
    }
    // Debounce sidebar list refreshes on state transitions
    const importantTypes = new Set([
      'session_info', 'assistant_message', 'turn_failed', 'chat_promoted_to_team',
      'chat_spawned_run', 'curator_run_update', 'system_notice',
      'run_started', 'member_updated', 'turn_started', 'turn_completed', 'run_continued', 'run_waiting_user', 'run_wrapping_up', 'run_paused', 'run_resumed',
      'run_completed', 'run_failed', 'run_stopped', 'agent_asked_user',
      'autonomy_updated', 'meta_entity_upserted', 'meta_entity_deleted',
    ]);
    if (importantTypes.has(ev.type)) {
      clearTimeout(refreshDebounceId);
      refreshDebounceId = setTimeout(async () => {
        if (ev.type === 'meta_entity_upserted' || ev.type === 'meta_entity_deleted') {
          await loadCatalog();
        }
        await Promise.all([loadChatsList(), loadRunsList()]);
        renderSidebar();
        if (state.tab === 'chats' && !state.creatingChat && state.activeChat && ev.scope === 'run') {
          const referencesRun = state.chatEvents.some((x) => {
            if (x.type !== 'chat_spawned_run' && x.type !== 'chat_promoted_to_team') return false;
            return parsePayload(x).run_id === ev.target_id;
          });
          if (referencesRun) {
            renderMainStage();
          }
        }
      }, 220);
    }
  };
}

// --- Topbar Rendering ---

function renderTopbar() {
  const profile = document.getElementById('brand-meta');
  profile.textContent = (state.catalog.active_profile_set || 'LOCAL').toUpperCase();
  profile.title = profile.textContent;
  const tab = state.tab==='runs' && state.creatingRun ? 'launch' : state.tab;
  for (const btn of document.querySelectorAll('[data-nav]')) {
    btn.setAttribute('aria-pressed',btn.dataset.nav===tab);
  }
  renderQuotas(state.system);
}

function renderSidebar() {
  const hdr = document.getElementById('sidebar-header');
  const list = document.getElementById('sidebar-list');
  if (state.tab !== 'library') return sessions(hdr, list);

  // Library sidebar
  const meta = kindMeta(state.libraryKind);
  hdr.innerHTML = `
    <div class="switch">
      ${['team','persona','skill'].map(kind => `
        <button type="button" aria-pressed="${state.libraryKind === kind}" data-action="lib-kind" data-kind="${kind}">${kindMeta(kind).plural} (${state.catalog[kind+'s'].length})</button>`).join('')}
    </div>
    <button type="button" class="btn btn-full" data-action="new-entity">${escapeHTML(meta.create)}</button>
  `;

  const items = getLibraryList(state.libraryKind);
  list.innerHTML = items.map((item) => {
    const active = !state.creatingEntity && state.selectedEntityId === item.id;
    const displayTitle = item.name || item.id;
    const showSlug = Boolean(item.id && displayTitle.trim().toLowerCase() !== item.id.trim().toLowerCase());
    if (state.libraryKind === 'skill') {
      const desc = (item.description || '').trim();
      return `
        <div class="nav-item ${active ? 'active' : ''}" data-action="select-entity" data-id="${escapeHTML(item.id)}">
          <div class="nav-item-top">
            <span class="nav-item-title">${escapeHTML(displayTitle)}</span>
            ${showSlug ? `<span class="badge nav-slug" title="${escapeHTML(item.id)}">${escapeHTML(item.id)}</span>` : ''}
          </div>
          ${desc ? `<div class="nav-desc" title="${escapeHTML(desc)}">${escapeHTML(desc)}</div>` : ''}
        </div>
      `;
    }
    const count = (item.members || []).length;
    const roleWord = count === 1 ? 'роль' : (count >= 2 && count <= 4 ? 'роли' : 'ролей');
    const subtitle = state.libraryKind === 'team'
      ? `${count} ${roleWord} · ${item.topology?.mode || 'directed'}`
      : `${item.default_tier || 'coder'} · ${item.workspace_access || 'readwrite'}`;
    return `
      <div class="nav-item ${active ? 'active' : ''}" data-action="select-entity" data-id="${escapeHTML(item.id)}">
        <div class="nav-item-top">
          <span class="nav-item-title">${escapeHTML(displayTitle)}</span>
        </div>
        <div class="nav-item-sub">
          ${showSlug ? `<span class="badge nav-slug" title="${escapeHTML(item.id)}">${escapeHTML(item.id)}</span>` : ''}
          <span>${escapeHTML(subtitle)}</span>
        </div>
      </div>
    `;
  }).join('');
}

function renderAll() {
  renderTopbar();
  renderSidebar();
  renderMainStage();
}

const roomResize = new ResizeObserver(entries => {
  for (const {target, contentRect} of entries) {
    if (!target.isConnected) continue;
    // Measure the unmasked text even when its parent is clamped.
    const brief = target.closest('.task-brief');
    const short = contentRect.height <= 2 * parseFloat(getComputedStyle(target).lineHeight);
    brief.classList.toggle('short', short);
    if (short && state.expanded) expandGoal(brief, false);
  }
});

function expandGoal(brief, expanded) {
  state.expanded = expanded;
  const toggle = brief.querySelector('button');
  brief.setAttribute('aria-expanded', expanded);
  toggle.setAttribute('aria-expanded', expanded);
  toggle.querySelector('span').textContent = expanded ? 'Свернуть' : 'Развернуть весь промпт';
  if (!expanded) brief.querySelector('.goal').scrollTop = 0;
}

function renderMainStage() {
  saveDrafts();
  const old = document.querySelector('#chat-stream,#run-feed-stream');
  const scope = state.tab === 'runs' ? 'run.'+state.activeRun?.id+'.'+state.runAgentFilter : 'chat.'+state.activeChat?.id;
  const position = old?.dataset.feedScope === scope && !isFollowing(old) ? old.scrollTop : null;
  renderStageContent();
  restoreDrafts(state.activeChat?.id,state.activeRun?.id);
  attachFeed(document.querySelector('#chat-stream,#run-feed-stream'),scope,position);
}

function renderStageContent() {
  roomResize.disconnect();
  const stage = document.getElementById('main-stage');
  if (!stage) return;
  const scope = state.tab==='runs' && !state.creatingRun ? state.activeRunId :
    state.tab==='chats' && !state.creatingChat ? state.activeChatId : '';
  if (!scope || stage.dataset.scope!==scope) closePeek();
  stage.dataset.scope=scope || '';

  // Preserve composer text & focus across live SSE re-renders
  const activeEl = document.activeElement;
  const activeId = activeEl && (activeEl.id === 'run-msg-input' || activeEl.id === 'chat-input') ? activeEl.id : null;
  const savedRunInput = document.getElementById('run-msg-input');
  const savedChatInput = document.getElementById('chat-input');
  const runDraft = savedRunInput ? {
    value: savedRunInput.value,
    selStart: savedRunInput.selectionStart,
    selEnd: savedRunInput.selectionEnd,
  } : null;
  const chatDraft = savedChatInput ? {
    value: savedChatInput.value,
    selStart: savedChatInput.selectionStart,
    selEnd: savedChatInput.selectionEnd,
  } : null;
  const savedInterrupt = document.getElementById('run-msg-interrupt')?.checked || false;

  if (state.tab === 'chats') {
    if (state.creatingChat || !state.activeChat) {
      stage.innerHTML = renderCreateChatForm();
    } else {
      const sameChat = savedChatInput?.dataset.chat===state.activeChatId;
      const composer = sameChat && document.querySelector('.composer-inner:has(.pick[aria-expanded=true])');
      stage.innerHTML = renderActiveChatView();
      if (composer) stage.querySelector('.composer-inner').replaceWith(composer);
      const nextChatInput = document.getElementById('chat-input');
      if (savedChatInput?.dataset.chat===state.activeChatId && nextChatInput && chatDraft && chatDraft.value) {
        nextChatInput.value = chatDraft.value;
      }
      if (activeId === 'chat-input' && nextChatInput) {
        nextChatInput.focus();
        if (chatDraft && chatDraft.selStart != null) {
          nextChatInput.setSelectionRange(chatDraft.selStart, chatDraft.selEnd);
        }
      }
      hydrateArtifactChips(stage);
    }
    return;
  }

  if (state.tab === 'runs') {
    if (state.creatingRun || !state.activeRun) {
      stage.innerHTML = renderCreateRunForm();
      previewLaunch();
    } else {
      const config = stage.querySelector('#configure');
      const canvas = stage.querySelector('.canvas');
      const sheetTop = stage.querySelector('.room-sheet')?.scrollTop || 0;
      const replies = stage.querySelectorAll('.ask-reply-input');
      const openPicker = stage.querySelector('.pick[aria-expanded=true]')?.parentElement;
      const viewer = stage.querySelector('.artifact-viewer-body')?.scrollTop;
      const oldRoom = stage.querySelector('.run-cockpit');
      const oldView = oldRoom?.dataset.mode;
      const previousArtifact = oldRoom?.querySelector('.artifact-chip[aria-pressed=true]')?.dataset.name;
      const briefScroll = stage.querySelector('.goal')?.scrollTop || 0;
      const sameRun = oldRoom?.dataset.id === state.activeRun.id;
      stage.innerHTML = renderTeamRoomView();
      const room = stage.querySelector('.run-cockpit');
      room.dataset.id = state.activeRun.id;
      room.dataset.mode = state.mode;
      paintRunFeed(room.querySelector('#run-feed-stream'));
      paintRunFeed(room.querySelector('.team-history'));
      if (oldView !== state.mode) room.classList.add('entering');
      const goal = stage.querySelector('.goal');
      if (goal) {
        roomResize.observe(goal.firstElementChild);
        if (sameRun) goal.scrollTop = briefScroll;
      }
      if (sameRun && oldView===state.mode) room.querySelector('.room-sheet')?.scrollTo(0,sheetTop);
      if (sameRun && canvas && canvas.innerHTML === room.querySelector('.canvas')?.innerHTML) {
        room.querySelector('.canvas').replaceWith(canvas);
      }

      // Keep local edits and scroll positions while SSE updates the run snapshot.
      if (sameRun && config?.querySelector('[data-role]')?.dataset.role === state.runAgentFilter) {
        const nextConfig = stage.querySelector('#configure');
        if (nextConfig) {
          config.querySelector('.role-metrics')?.replaceWith(nextConfig.querySelector('.role-metrics'));
          nextConfig.replaceWith(config);
        }
      }
      room.querySelector('.artifacts-tabs [aria-pressed=true]')?.scrollIntoView({block:'nearest', inline:'nearest'});
      if (viewer && sameRun && previousArtifact === state.selectedArtifactName) {
        stage.querySelector('.artifact-viewer-body')?.scrollTo(0,viewer);
      }
      if (sameRun && openPicker && !openPicker.isConnected && openPicker.firstElementChild.id) {
        const next = document.getElementById(openPicker.firstElementChild.id);
        next?.closest('.picker')?.replaceWith(openPicker);
      }
      const nextRunInput = document.getElementById('run-msg-input');
      if (sameRun && nextRunInput && runDraft && runDraft.value) {
        nextRunInput.value = runDraft.value;
      }
      const nextInterrupt = document.getElementById('run-msg-interrupt');
      if (sameRun && nextInterrupt && !nextInterrupt.disabled && savedInterrupt) {
        nextInterrupt.checked = true;
      }
      if (activeId === 'run-msg-input' && nextRunInput) {
        nextRunInput.focus();
        if (runDraft && runDraft.selStart != null) {
          nextRunInput.setSelectionRange(runDraft.selStart, runDraft.selEnd);
        }
      }
      if (sameRun) {
        for (const previous of replies) {
          const reply = stage.querySelector(`.ask-reply-input[data-seq="${CSS.escape(previous.dataset.seq)}"]`);
          if (!reply) continue;
          reply.value = previous.value;
          if (previous === activeEl) {
            reply.focus({preventScroll:true});
            reply.setSelectionRange(previous.selectionStart,previous.selectionEnd);
          }
        }
      }
    }
    return;
  }

  stage.innerHTML = renderLibraryView();
  if (state.creatingEntity || state.validationResult) schedulePreview(document.querySelector('#lib-editor-content'));
}

// ============================================================================
// 1. SINGLE CHAT SCREEN
// ============================================================================

const chatBoards = new Map();
function hydrateArtifactChips(stage) {
  for (const chip of stage.querySelectorAll('[data-action=chat-artifact]')) {
    const {id,name}=chip.dataset;
    if (!chatBoards.has(id)) chatBoards.set(id,api('/api/runs/'+encodeURIComponent(id)+'/artifacts').catch(()=>[]));
    chatBoards.get(id).then(artifacts=>{
      const art=artifacts.find(a=>a.name===name);
      if (chip.isConnected && art) chip.textContent+=' · rev '+Number(art.revision);
    });
  }
}

async function selectChat(chatId) {
  saveDrafts();
  chatBoards.clear();
  closeSessionStreams();
  state.tab = state.sidebarTab = 'chats';
  state.creatingChat = false;
  state.activeChatId = chatId;
  try {
    const detail = await api(`/api/chats/${encodeURIComponent(chatId)}`);
    if (state.tab !== 'chats' || state.activeChatId !== chatId) return;
    state.activeChat = detail;
    state.chatEvents = detail.events || [];
    state.chatGenerating = Boolean(detail.active);
    renderAll();

    const maxSeq = detail.last_seq ?? state.chatEvents.at(-1)?.seq ?? 0;
    connectChatSSE(chatId, maxSeq);
  } catch (err) {
    toast(`Не удалось открыть чат: ${err.message}`);
  }
}

function connectChatSSE(chatId, afterSeq) {
  if (chatES) chatES.close();
  chatES = new EventSource(`/api/chats/${encodeURIComponent(chatId)}/events?after_seq=${afterSeq}`);
  chatES.onmessage = (e) => {
    if (state.activeChatId !== chatId) return;
    let ev = null;
    try { ev = JSON.parse(e.data); } catch { return; }
    if (!ev) return;

    if (!(ev.seq > afterSeq)) return;
    afterSeq = ev.seq;
    state.chatEvents.push(ev);

    if (ev.type === 'user_message' || ev.type === 'thought_delta' || ev.type === 'text_delta' || ev.type === 'tool_call') {
      if (!state.chatGenerating) {state.chatGenerating = true;renderSidebar();}
    }
    if (ev.type === 'assistant_message' || ev.type === 'turn_failed') {
      state.chatGenerating = false;
      loadChatsList().then(renderSidebar);
    }
    if (ev.type === 'session_info') {
      const p = parsePayload(ev);
      if (p.title && state.activeChat) {
        state.activeChat.title = p.title;
        loadChatsList().then(renderSidebar);
      }
    }
    if (ev.type === 'autonomy_updated') {
      const p = parsePayload(ev);
      if (p.autonomy && state.activeChat) {
        state.activeChat.autonomy = p.autonomy;
      }
    }
    if (ev.type === 'chat_spawned_run' || ev.type === 'curator_run_update') {
      loadRunsList().then(() => {
        renderSidebar();
        if (state.tab === 'chats' && !state.creatingChat && state.activeChatId === chatId) {
          renderMainStage();
        }
      });
    }
    if (ev.type === 'meta_entity_upserted' || ev.type === 'meta_entity_deleted') {
      loadCatalog();
    }

    if (state.tab === 'chats' && !state.creatingChat) {
      if (['thought_delta','text_delta','tool_call','tool_call_update'].includes(ev.type)) {
        scheduleFeed(updateChatTurn);
      } else if (ev.type !== 'usage_update') renderMainStage();
    }
  };
}

function openPromoteModal() {
  const c = state.activeChat;
  if (!c) return;
  const modal = document.getElementById('modal-root');
  if (!modal) return;

  const lastUser = [...state.chatEvents].reverse().find((e) => e.type === 'user_message');
  const suggestedGoal = lastUser
    ? `Выполнить и проверить задачу на основе чата «${c.title}» (контекст опубликован на доске в chat-context.md):\n${parsePayload(lastUser).text || ''}`
    : `Продолжить и выполнить задачу из чата «${c.title}» (см. chat-context.md на доске)`;

  const teamOptions = state.catalog.teams.map((t) => {
    const n = (t.members || []).length;
    const rw = n === 1 ? 'роль' : (n >= 2 && n <= 4 ? 'роли' : 'ролей');
    return `<option value="${escapeHTML(t.id)}">${escapeHTML(t.name)} (${escapeHTML(t.id)} · ${n} ${rw})</option>`;
  }).join('');

  modal.innerHTML = `
    <form id="form-promote-chat" class="modal-card">
      <h3 style="margin:0 0 6px;">Передать чат команде</h3>
      <div class="modal-body">
        <p style="margin:0 0 16px;font-size:12.5px;color:var(--text-muted);">
          История этого чата будет сохранена на общей доске как <code>chat-context.md</code> (рев. 1) и передана ведущей роли команды.
        </p>
        <div class="form-group">
          <label for="promote-team">Целевая команда</label>
          ${picker(`id="promote-team" name="team_id" required`, `${teamOptions}`, 'Команда')}
        </div>
        <div class="form-group">
          <label for="promote-goal">Цель для команды</label>
          <textarea id="promote-goal" name="goal" rows="4" required>${escapeHTML(suggestedGoal)}</textarea>
        </div>
        <div class="form-grid">
          <div class="form-group">
            <label for="promote-cwd">Рабочая папка (Cwd)</label>
            <input id="promote-cwd" name="cwd" type="text" class="mono-input" value="${escapeHTML(c.cwd || '')}">
          </div>
        ${contextField('promote', c)}
          <div class="builder">${builder(state.catalog.teams[0])}</div>
        </div>
        <label class="interrupt-label">
          <input type="checkbox" name="unattended">
          <span>${unattendedHint}</span>
        </label>
      </div>
      <div class="modal-actions">
        <button type="button" class="btn" data-action="close-modal">Отмена</button>
        <button type="submit" class="btn btn-primary">Запустить команду</button>
      </div>
    </form>
  `;
  restoreDrafts(state.activeChat?.id, state.activeRun?.id);
  modal.classList.remove('hidden');
}

// ============================================================================
// 2. TEAM ROOM SCREEN
// ============================================================================

function renderCreateRunForm() {
  const teams = state.catalog.teams;
  const firstTeam = teams[0];
  const teamOptions = teams.map((t) => {
    const n = (t.members || []).length;
    const rw = n === 1 ? 'роль' : (n >= 2 && n <= 4 ? 'роли' : 'ролей');
    return `<option value="${escapeHTML(t.id)}">${escapeHTML(t.name)} (${escapeHTML(t.id)} · ${n} ${rw})</option>`;
  }).join('');

  return `
    <div class="stage-scroll launch">
      <form id="form-create-run" class="form-container">
        <h2 class="form-title">Новый запуск</h2>
        <p class="form-subtitle">Координация специализированных ролей вокруг общей доски артефактов с гибернацией процессов, контролем времени, ходов и лимитов подписок.</p>

        <div class="form-group">
          <label for="run-team">Топология команды</label>
          ${picker(`id="run-team" name="team_id" required`, `${teamOptions}`, 'Команда')}
        </div>

        <div class="builder">${builder(firstTeam)}</div>
        <div class="form-group">
          <label for="run-goal">Цель и критерии готовности</label>
          <textarea id="run-goal" name="goal" rows="4" placeholder="Опишите, что команда должна спроектировать, реализовать, замерить или проверить…" required></textarea>
        </div>

        <div class="form-group">
          <label for="run-cwd">Рабочая папка (Cwd)</label>
          <input id="run-cwd" name="cwd" type="text" class="mono-input" placeholder="Оставьте пустым для ~/HarnessWorkspaces/YYYY-MM-DD-...">
        </div>
        ${contextField('run')}

        <div class="form-grid" style="grid-template-columns: 1fr 1fr;">
          <div class="form-group">
            <label for="run-wall-time">Лимит времени (напр. 1h, 6h)</label>
            <input id="run-wall-time" name="max_wall_time" type="text" class="mono-input" placeholder="По умолчанию из команды">
          </div>
          <div class="form-group">
            <label for="run-max-turns">Лимит ходов</label>
            <input id="run-max-turns" name="max_total_turns" type="number" min="0" placeholder="По умолчанию из команды">
          </div>
        </div>

        <div class="form-group">
          <label class="interrupt-label">
            <input id="run-unattended" type="checkbox" name="unattended">
            <span>${unattendedHint}</span>
          </label>
        </div>

        <div style="display:flex;justify-content:flex-end;gap:8px;">
          ${state.runs.length > 0 ? `<button type="button" class="btn" data-action="cancel-new-run">Отмена</button>` : ''}
          <button type="submit" class="btn btn-primary">Запустить команду</button>
        </div>
      </form>
      <section id="launch-preview"></section>
    </div>
  `;
}

function previewLaunch() {
  const form=document.querySelector('#form-create-run');
  if (!form) return;
  const team=state.catalog.teams.find(t=>t.id===form.elements.team_id.value);
  if (!team) return;
  const values=overrides(form);
  const selected=form.querySelector('.chosen')?.dataset.role;
  document.querySelector('#launch-preview').innerHTML=`<small>СХЕМА / ${escapeHTML(team.id)}</small>
    <h2>${escapeHTML(team.name)}</h2><p>${escapeHTML(team.description)}</p>
    ${teamSheet(team,{member_overrides:values},[],selected)}
    <h4>Спецификация ролей</h4>
    ${Object.entries(values).map(([id,m])=>`<div class="spec-row"><strong>@${escapeHTML(id)}</strong><span>${escapeHTML(m.persona_id)}</span>
      <span>${escapeHTML(m.model)} · ${escapeHTML(effortNames[m.effort] || m.effort)}</span><span>${escapeHTML(formatAutonomyBadge(m.autonomy))}</span></div>`).join('')}`;
}

async function selectRun(runId) {
  saveDrafts();
  closeSessionStreams();
  state.tab = state.sidebarTab = 'runs';
  Object.assign(state,{creatingRun:false, mode:['graph','stream','artifacts'].includes(stored('mode'))?stored('mode'):'split', prevMode:'split', artWide:false, expanded:false, configure:false});
  state.activeRunId = runId;
  state.runAgentFilter = 'all';
  state.runMsgTarget = draftTarget(runId) || '';
  try {
    const detail = await api(`/api/runs/${encodeURIComponent(runId)}`);
    if (state.tab !== 'runs' || state.activeRunId !== runId) return;
    state.activeRun = detail;
    state.runArtifacts = detail.artifacts || [];
    state.runEvents = detail.events || [];

    state.selectedArtifact = null;
    state.artifactRawMode = false;
    if (state.runArtifacts.length > 0) {
      const keep = state.runArtifacts.find((a) => a.name === state.selectedArtifactName) || state.runArtifacts[0];
      await loadArtifactContent(runId, keep.name, false);
    } else {
      state.selectedArtifactName = null;
      state.selectedArtifact = null;
    }

    if (state.activeRun !== detail || state.tab !== 'runs' || state.activeRunId !== runId || state.creatingRun) return;
    renderAll();
    connectRunSSE(runId, detail.last_seq ?? state.runEvents.at(-1)?.seq ?? 0);
  } catch (err) {
    toast(`Не удалось открыть запуск: ${err.message}`);
  }
}

const syncRunTypes = new Set([
  'run_started', 'run_continued', 'run_waiting_user', 'user_message', 'agent_hibernated', 'agent_resumed',
  'turn_started', 'turn_completed', 'turn_cancelled_or_failed',
  'permission_requested', 'permission_resolved', 'agent_asked_user',
  'artifact_updated', 'member_updated', 'autonomy_updated', 'run_wrapping_up', 'run_paused', 'run_resumed',
  'run_completed', 'run_failed', 'run_stopped',
]);

function paintRunFeed(feed) {
  if (!feed) return;
  const filter = feed.id === 'run-feed-stream' ? state.runAgentFilter : 'all';
  renderRunFeed(feed,state.activeRun,state.runEvents,filter);
  if (feed.querySelector('.ask-reply-input:not([data-draft])')) {
    restoreDrafts(state.activeChat?.id,state.activeRun.id,feed);
  }
}

function updateRoomMetrics(stage) {
  const r = state.activeRun;
  const id = state.runAgentFilter;
  patch(stage.querySelector('.run-kpis'),fragment(renderRunKPIs(r)));
  const summary = stage.querySelector('#configure > small');
  if (summary && r.agents?.[id]) patch(summary,fragment(roleSummary(r.agents[id])));
  for (const node of stage.querySelectorAll('.role-metrics')) {
    patch(node,fragment(roleMetrics(r,state.runEvents,id)));
  }
}

function updateRoomStatus(stage) {
  const r = state.activeRun;
  patch(stage.querySelector('.run-title-group .indicator'),fragment(indicator(r.status)));
  const tab = stage.querySelector('button[data-mode=artifacts]');
  tab.lastChild.textContent = ` Артефакты (${state.runArtifacts.length})`;
  const pane = stage.querySelector('.artifacts-pane');
  if (pane) patch(pane,fragment(renderArtifacts(r)));
  const actions = stage.querySelector('.run-actions');
  const fresh = fragment(renderRunActions(r));
  const ops = el => Array.from(el.querySelectorAll('[data-op]'),b=>b.dataset.op).join();
  if (ops(actions) !== ops(fresh)) actions.replaceWith(fresh);
  else if (actions.querySelector('input').value !== fresh.querySelector('input').value) {
    replaceOptions(actions.querySelector('input'),fresh.querySelector('template').innerHTML);
  }

  const input = stage.querySelector('#run-msg-input');
  if (input) {
    const {placeholder,composerPlaceholder,composerBtnLabel} = composerLabels(r);
    input.placeholder = placeholder;
    input.title = composerPlaceholder;
    const interrupt = stage.querySelector('#run-msg-interrupt');
    interrupt.disabled = !isActivelyExecutingRunStatus(r.status);
    if (interrupt.disabled) interrupt.checked = false;
    interrupt.closest('label').classList.toggle('disabled',interrupt.disabled);
    input.form.querySelector('button[type=submit]').firstChild.textContent = composerBtnLabel+' ';
  }
}

function connectRunSSE(runId, lastSeq) {
  runES?.close();
  const path = '/api/runs/' + encodeURIComponent(runId);
  const source = runES = new EventSource(path+'/events?after_seq='+lastSeq);
  const active = () => runES === source && state.activeRunId === runId;
  let frame, statusDirty = false, historyDirty = false, metricsDirty = false;

  function scheduleRoom(status, history) {
    if (state.tab !== 'runs' || state.creatingRun) return;
    statusDirty ||= status;
    historyDirty ||= history;
    if (frame) return;
    frame = requestAnimationFrame(()=>{
      frame = null;
      if (!active()) return;
      const stage = document.getElementById('main-stage');
      if (stage.querySelector('.run-cockpit')?.dataset.id !== runId) return;
      if (statusDirty) updateRoomStatus(stage);
      if (metricsDirty || statusDirty) updateRoomMetrics(stage);
      const canvas = stage.querySelector('.canvas');
      if (canvas) {
        const team = state.catalog.teams.find(t=>t.id === state.activeRun.team_id);
        patch(canvas,fragment(graph(state.activeRun,team,state.runEvents,state.runAgentFilter)));
      }
      if (historyDirty) paintRunFeed(stage.querySelector('.team-history'));
      statusDirty = historyDirty = metricsDirty = false;
    });
  }

  let syncing = false, pending = false;
  function scheduleRunSync() {
    if (syncing) {
      pending = true;
      return;
    }
    syncing = true;
    setTimeout(async ()=>{
      if (!active()) return;
      pending = false;
      try {
        const latest = await api(path+'?events=0');
        if (!active()) return;
        mergeToolCounts(latest);
        state.activeRun = latest;
        state.runArtifacts = latest.artifacts || [];
        const selected = state.runArtifacts.find(a=>a.name === state.selectedArtifactName) || state.runArtifacts[0];
        if (selected && (selected.name !== state.selectedArtifact?.name || selected.revision !== state.selectedArtifact?.revision)) {
          await loadArtifactContent(runId,selected.name,false);
          if (!active()) return;
        }
        scheduleRoom(true,true);
        if (document.getElementById('run-feed-stream')) scheduleFeed(paintRunFeed);
      } catch (err) {
        if (active()) toast('Не удалось обновить запуск: '+err.message);
      } finally {
        syncing = false;
        if (active() && pending) scheduleRunSync();
      }
    },200);
  }

  // Count actual calls, never their progress updates. A snapshot can already
  // include a call queued for SSE delivery, so use the journal as a lower bound.
  const tools = new Map();
  const calls = new Map();
  let totalCalls = 0;
  function recordCall(ev) {
    totalCalls++;
    calls.set(ev.agent_id,(calls.get(ev.agent_id) || 0) + 1);
    tools.set(ev.agent_id,parsePayload(ev).tool_call_id);
  }
  function mergeToolCounts(run) {
    if (run.metrics) run.metrics.total_tool_calls = Math.max(run.metrics.total_tool_calls || 0,totalCalls);
    for (const [id,count] of calls) {
      const agent = run.agents?.[id];
      if (agent) agent.tool_calls = Math.max(agent.tool_calls || 0,count);
    }
  }
  for (const ev of state.runEvents) if (ev.type === 'tool_call') recordCall(ev);
  source.onmessage = e => {
    if (!active()) return;
    let ev;
    try { ev = JSON.parse(e.data); } catch { return; }
    if (!ev || !(ev.seq > lastSeq)) return;
    lastSeq = ev.seq;
    state.runEvents.push(ev);

    const delta = ev.type === 'thought_delta' || ev.type === 'text_delta';
    const tool = ev.type === 'tool_call' || ev.type === 'tool_call_update';
    if (tool) {
      const agent = state.activeRun.agents?.[ev.agent_id];
      const p = parsePayload(ev);
      if (ev.type === 'tool_call') {
        recordCall(ev);
        mergeToolCounts(state.activeRun);
        metricsDirty = true;
      }
      if (agent && (!tools.has(ev.agent_id) || tools.get(ev.agent_id) === p.tool_call_id)) {
        const done = ['completed','failed','cancelled'].includes(p.tool_status);
        agent.current_tool = done ? '' : p.tool_name || agent.current_tool;
        agent.status = done ? 'thinking' : 'tool';
      }
    }
    if (syncRunTypes.has(ev.type)) scheduleRunSync();
    if (delta || tool) {
      if (state.runAgentFilter === ev.agent_id && document.getElementById('run-feed-stream')) scheduleFeed(paintRunFeed);
      if (tool) scheduleRoom(false,false);
      return;
    }
    if (ev.type === 'usage_update') return;
    if (document.getElementById('run-feed-stream')) scheduleFeed(paintRunFeed);
    scheduleRoom(false,true);
  };
}

async function loadArtifactContent(runId, name, rerender = true) {
  state.selectedArtifactName = name;
  const artifact = await api(`/api/runs/${encodeURIComponent(runId)}/artifacts/${encodeURIComponent(name)}`).catch(() => null);
  if (state.activeRunId !== runId || state.selectedArtifactName !== name) return;
  state.selectedArtifact = artifact;
  if (rerender) renderMainStage();
}

function setMode(mode) {
  if (mode === 'artifacts' && state.mode !== mode) state.prevMode = state.mode;
  state.mode = mode;
  state.artWide = false;
  remember('mode',mode);
}

function openArtifact(name) {
  setMode('artifacts');
  if (state.selectedArtifact?.name === name && state.selectedArtifactName === name) renderMainStage();
  else loadArtifactContent(state.activeRunId, name);
}

function isActivelyExecutingRunStatus(st) {
  return st === 'running' || st === 'wrapping_up';
}

function computeRunElapsedMs(run) {
  if (!run) return 0;
  const baseMs = Number((run.metrics && run.metrics.wall_time_ms) || 0);
  if (!isActivelyExecutingRunStatus(run.status)) {
    if (baseMs > 0) return baseMs;
    if (run.completed_at && run.started_at) {
      return Math.max(0, new Date(run.completed_at).getTime() - new Date(run.started_at).getTime());
    }
    return 0;
  }
  const anchor = run.updated_at || run.started_at;
  if (anchor) {
    return baseMs + Math.max(0, Date.now() - new Date(anchor).getTime());
  }
  return baseMs;
}

function tickRunTimer() {
  if (state.tab !== 'runs' || state.creatingRun || !state.activeRun) return;
  if (!isActivelyExecutingRunStatus(state.activeRun.status)) return;
  const el = document.getElementById('run-elapsed-timer');
  if (el) {
    el.textContent = formatDuration(computeRunElapsedMs(state.activeRun));
  }
}

function composerLabels(r) {
  const isActivelyRunning = isActivelyExecutingRunStatus(r.status);
  const composerPlaceholder = isActivelyRunning
    ? 'Написать @участнику команды (Enter — отправить, Shift+Enter — новая строка)…'
    : 'Дать команде следующую задачу или задать вопрос @участнику (память и артефакты сохранены)…';
  // The ready / waiting_user state accepts follow-ups without starting a new run.
  const composerBtnLabel = isActivelyRunning ? 'Отправить' : 'Продолжить';
  const placeholder = r.status === 'waiting_user' ? 'Ответить команде…' : 'Сообщение…';
  return {composerPlaceholder,composerBtnLabel,placeholder};
}

function renderRunComposer(r, memberIds, isActivelyRunning) {
  const defaultTarget = (state.runMsgTarget && memberIds.includes(state.runMsgTarget))
    ? state.runMsgTarget
    : (state.runAgentFilter !== 'all' && memberIds.includes(state.runAgentFilter) ? state.runAgentFilter : r.entry_agent_id);
  const {composerPlaceholder,composerBtnLabel,placeholder} = composerLabels(r);
  return `
        <form id="form-send-run-msg" class="run-composer">
          ${picker(`id="run-msg-target" class="select-sm" title="Получатель в команде"`, `${memberIds.map((id) => `<option value="${escapeHTML(id)}" ${defaultTarget === id ? 'selected' : ''}>@${escapeHTML(id)}${id === r.entry_agent_id ? ' (вход)' : ''}</option>`).join('')}`, `Получатель в команде`)}
          <textarea id="run-msg-input" rows="1" placeholder="${placeholder}" title="${escapeHTML(composerPlaceholder)}"></textarea>
          <label class="interrupt-label ${!isActivelyRunning ? 'disabled' : ''}" title="Прервать текущий ход выбранного агента и доставить сообщение немедленно с высоким приоритетом">
            <input id="run-msg-interrupt" type="checkbox" ${!isActivelyRunning ? 'disabled' : ''}>
            <span>Прервать</span>
          </label>
          <button type="submit" class="btn btn-sm btn-primary">${composerBtnLabel} ${icon("send")}</button>
        </form>
  `;
}

function renderRunActions(r) {
  const isTerminal = isTerminalRunStatus(r.status);
  const isPaused = r.status === 'paused' || r.status === 'paused_quota' || r.status === 'paused_interrupted';
  const runAutonomy = normalizeAutonomyUI(r.autonomy || 'workspace-auto');
  const isActivelyRunning = isActivelyExecutingRunStatus(r.status);
  return `<div class="run-actions">
          ${picker(`id="live-run-autonomy" class="select-sm" aria-label="Доступ команды" title="Переключить режим доступа для всех ролей"`, `${runAutonomy === 'mixed' ? `<option value="mixed" selected disabled>По ролям (смешанный)</option>` : ''}
            <option value="full-auto" ${runAutonomy === 'full-auto' ? 'selected' : ''}>Полный доступ (всем)</option>
            <option value="workspace-auto" ${runAutonomy === 'workspace-auto' ? 'selected' : ''}>Рабочая папка (всем)</option>
            <option value="supervised" ${runAutonomy === 'supervised' ? 'selected' : ''}>С подтверждением (всем)</option>`, `Переключить режим доступа для всех ролей`)}
          ${[[isActivelyRunning,'pause','Пауза'],[isPaused,'resume','Продолжить'],
            [r.status === 'running','wrapup','Итог'],[!isTerminal,'stop','Стоп']]
            .filter(([enabled]) => enabled).map(([,op,label]) =>
              `<button class="btn btn-sm" data-action="run-ctrl" data-op="${op}" aria-label="${label}" title="${label}${op === 'wrapup' ? ' — остановить второстепенных агентов и запросить финальный отчёт' : ''}">${icon(op)} ${label}</button>`).join('')}
      </div>`;
}

function renderRunKPIs(r) {
  return `<div class="run-kpis">
        <span>${icon('clock')} <strong id="run-elapsed-timer">${escapeHTML(formatDuration(computeRunElapsedMs(r)))}</strong></span>
        <span><strong>${Number(r.metrics?.total_turns || 0)}</strong> ходов</span>
        <span ${state.roomMetrics?"":"hidden"}><strong>${Number(r.metrics?.total_tool_calls || 0)}</strong> вызовов</span>
        <span ${state.roomMetrics?"":"hidden"}><strong>${Number(r.metrics?.total_tokens || 0).toLocaleString('ru-RU')}</strong> токенов</span>
      </div>`;
}

function roleSummary(selectedAgentSnap) {
  return `<small>${escapeHTML(selectedAgentSnap.persona_id)} · ${Number(selectedAgentSnap.turns_completed || 0)} ходов · ${Number(selectedAgentSnap.tool_calls || 0)} вызовов</small>`;
}

function renderArtifacts(r) {
  const artifactsListHTML = state.runArtifacts.map(a => `
    <button class="artifact-chip" aria-pressed="${a.name === state.selectedArtifactName}" data-action="select-artifact"
      title="${escapeHTML(a.summary || '')}" data-name="${escapeHTML(a.name)}">§
      <span>${escapeHTML(a.name)} · rev ${Number(a.revision)}
        <small>@${escapeHTML(a.author || 'team')}${a.summary ? ' · ' + escapeHTML(a.summary) : ''}</small>
      </span>
    </button>`).join('');

  let viewerHTML = `<div class="empty-state" style="padding:20px;font-size:12.5px;">${state.runArtifacts.length ? 'Артефакт недоступен' : 'Артефактов на доске пока нет'}</div>`;
  if (state.selectedArtifact) {
    const art = state.selectedArtifact;
    const downloadUrl = `/api/runs/${encodeURIComponent(r.id)}/artifacts/${encodeURIComponent(art.name)}?download=1`;
    viewerHTML = `
      <div class="artifact-viewer-toolbar">
        <span style="font-family:var(--font-mono);font-size:11.5px;font-weight:700;">Рев. ${Number(art.revision)} · @${escapeHTML(art.author || 'team')}</span>
        <div style="display:flex;gap:4px;">
          <div class="switch"><button type="button" data-action="artifact-doc" aria-pressed="${!state.artifactRawMode}">Документ</button>
            <button type="button" data-action="toggle-artifact-raw" aria-pressed="${state.artifactRawMode}">Raw MD</button></div>
          <button class="btn btn-xs" data-action="wide" title="Развернуть или свернуть документ">${state.artWide?'⤡':'⤢'}</button>
          <button type="button" class="btn btn-xs" data-action="copy-artifact">Копировать</button>
          <a class="btn btn-xs" href="${escapeHTML(downloadUrl)}" download="${escapeHTML(art.name)}" style="text-decoration:none;">Скачать</a>
        </div>
      </div>
      <div class="artifact-viewer-body">
        ${state.artifactRawMode
          ? `<pre style="margin:0;white-space:pre-wrap;font-family:var(--font-mono);font-size:12px;">${escapeHTML(art.content)}</pre>`
          : `<div class="md-body">${renderMarkdown(art.content)}</div>`
        }
      </div>
    `;
  }

  return `<section class="artifacts-pane">
        <div class="artifacts-hdr"><div class="artifacts-tabs">${artifactsListHTML}</div>
          <button data-action="close-artifacts" aria-label="Закрыть артефакты" title="Закрыть артефакты">${icon('close')}</button></div>
        ${viewerHTML}</section>`;
}

function renderTeamRoomView() {
  const r = state.activeRun;
  const teamDef = state.catalog.teams.find((t) => t.id === r.team_id);

  const agentsMap = r.agents || {};
  const memberIds = [...new Set([
    ...(teamDef?.members || []).map(m => m.id),
    ...Object.keys(agentsMap)
  ])];

  const isActivelyRunning = isActivelyExecutingRunStatus(r.status);

  const selectedAgentSnap = agentsMap[state.runAgentFilter] ||
    teamDef?.members?.find(member => member.id === state.runAgentFilter);

  const id = state.runAgentFilter;
  const mode = state.mode;
  const modes = [
    ['split','split','Сплит'], ['graph','nodes','Полный граф'],
    ['stream','stream','Лента'], ['artifacts','files',`Артефакты (${state.runArtifacts.length})`]
  ];
  const hasSourceChat = Boolean(r.source_chat_id);

  return `<header class="run-header">
    <div class="row">
      <div class="run-title-group">
        ${hasSourceChat ? `<button type="button" class="btn btn-sm btn-back-chat" data-action="jump-chat" data-id="${escapeHTML(r.source_chat_id)}" title="Вернуться в чат-куратор">← К чату</button>` : ''}
        <small class="sheet-id">${sessionCode('runs',r.id)}</small>${indicator(r.status)}
        <strong title="${escapeHTML(r.team_name || r.team_id)}">${escapeHTML(r.team_name || r.team_id)}</strong>
      </div>
      ${renderRunActions(r)}
    </div>
    <div class="row">
      <div class="switch">${modes.map(([key,glyph,label]) =>
        `<button data-action="mode" data-mode="${key}" aria-pressed="${mode === key}">${icon(glyph)} ${label}</button>`).join('')}</div>
      <div class="row"><button data-action="room-metrics" aria-pressed="${!!state.roomMetrics}">Σ Метрики</button>
      ${renderRunKPIs(r)}</div>
    </div>
    ${workspacePaths(r)}
    </header>
    ${state.roomMetrics ? roleMetrics(r,state.runEvents,id) : ""}
    <div class="run-cockpit ${mode} ${state.artWide?"wide":""}">
      ${['split','graph'].includes(mode) ? `<div class="room-sheet">
    <div class="task-brief" data-goal-brief data-action="goal" aria-expanded="${state.expanded}">
      <div class="brief-label">Задача</div><div class="goal" id="goal-text"><span>${escapeHTML(r.goal)}</span></div>
      <button class="goal-toggle" aria-controls="goal-text" aria-expanded="${state.expanded}">
        <span>${state.expanded ? 'Свернуть' : 'Развернуть весь промпт'}</span>${icon('down')}
      </button>
    </div>
        ${graph(r,teamDef,state.runEvents,id)}
        ${mode==='split' && selectedAgentSnap ? `<h4>Журнал передач</h4><div class="team-history"></div>`:''}
      </div>` : ''}
      ${mode === 'artifacts' ? renderArtifacts(r) : ''}
      ${mode==='split'?splitter('side'):mode==='artifacts'?splitter('art'):''}
      ${mode !== 'graph' ? `<div class="feed-pane">
        <div class="feed-filter-banner">
          ${id === 'all' ? `<strong>${icon('stream')} Журнал передач</strong>` : `
          <button class="btn btn-sm" data-action="filter-agent" data-agent="all" title="Вернуться к общей ленте">${icon('close')} @${escapeHTML(id)}</button>
          <div class="switch">
            <button data-action="trace" aria-pressed="${!state.configure}">Журнал</button>
            <button data-action="configure" aria-pressed="${state.configure}">Инспектор</button>
          </div>`}
        </div>
        ${state.configure && selectedAgentSnap ? `<form id="configure" class="feed-stream">
          ${roleSummary(selectedAgentSnap)}
          ${roleMetrics(r,state.runEvents,id)}
          ${roleCard({...selectedAgentSnap,agent_id:id})}<button class="btn btn-primary">Применить</button></form>`
          : `<div id="run-feed-stream" class="feed-stream"></div>`}
        ${state.configure && selectedAgentSnap ? '' : renderRunComposer(r,memberIds,isActivelyRunning)}
      </div>` : ''}
    </div>`;
}
// ============================================================================
// EVENT BINDING (100% CSP-Compliant: Zero Inline Event Handlers)
// ============================================================================

function bindTopbarEvents() {
  document.querySelectorAll('.top-tab').forEach((btn) => {
    btn.addEventListener('click', async () => {
      document.getElementById('toast-container').replaceChildren();
      saveDrafts();
      const tab=btn.dataset.nav;
      if (tab==='chats') {
        const id=state.activeChatId || state.chats[0]?.id;
        if (id) return selectChat(id);
        state.creatingChat=true;
      } else if (tab==='runs') {
        const id=state.activeRunId || state.runs[0]?.id;
        if (id) return selectRun(id);
        state.creatingRun=true;
      }
      state.tab=tab;
      if (tab!=='library') state.sidebarTab=tab;
      if (state.tab === 'library' && !state.selectedEntityId && !state.creatingEntity) {
        selectLibraryEntity(state.libraryKind, null);
      }
      renderAll();
    });
  });
}

function bindDelegatedEvents() {
  // Click delegation
  document.addEventListener('click', async (e) => {
    const target = e.target.closest('[data-action]');
    if (!target) return;
    saveDrafts();
    const action = target.dataset.action;

    switch (action) {
      case 'quota-auto':
        setQuotaInterval(target.dataset.minutes);
        remember('quota.auto', String(quotaMinutes));
        break;
      case 'refresh-quota':
        await refreshQuota();
        break;
      case 'room-metrics':
        state.roomMetrics=!state.roomMetrics;
        renderMainStage();
        break;
      case 'follow':
        follow();
        break;
      case 'metrics':
        target.setAttribute('aria-pressed', document.body.classList.toggle('metrics'));
        break;
      case 'wide':
        state.artWide = !state.artWide;
        renderMainStage();
        break;
      case 'sheet-node': {
        const sheet=target.closest('.drawing');
        for (const node of sheet.querySelectorAll('.node')) {
          node.classList.toggle('selected',node===target);
          node.setAttribute('aria-pressed',node===target);
        }
        const selector=`[data-role="${CSS.escape(target.dataset.agent)}"]`;
        const role=document.querySelector('#form-create-run '+selector+',.library-card '+selector);
        if (role) {
          role.scrollIntoView({block:'nearest'});
          role.querySelector('.pick')?.focus({preventScroll:true});
          role.parentElement.querySelectorAll('[data-role]').forEach(el=>el.classList.toggle('chosen',el===role));
        }
        break;
      }
      case 'sessions':
        state.sidebarTab = target.dataset.sidebarTab;
        renderSidebar();
        break;
      case 'close-artifacts':
      case 'mode':
        setMode(target.dataset.mode || state.prevMode);
        renderMainStage();
        break;
      case 'goal':
        if (!target.classList.contains('short')) expandGoal(target, !state.expanded);
        break;
      case 'trace':
      case 'configure':
        state.configure = action === 'configure';
        renderMainStage();
        break;
      case 'grant-all':
        target.form.querySelectorAll('[data-field=autonomy]').forEach(el => setPickerValue(el,'full-auto'));
        previewLaunch();
        break;
      case 'copy-code': {
        const block = target.closest('.md-codeblock');
        const code = block ? block.querySelector('code')?.textContent || '' : '';
        await navigator.clipboard?.writeText(code);
        toast('Фрагмент кода скопирован');
        break;
      }
      case 'new-chat':
        state.tab = state.sidebarTab = 'chats';
        state.creatingChat = true;
        renderAll();
        break;
      case 'cancel-new-chat':
        if (state.activeChatId && !chatES) return selectChat(state.activeChatId);
        state.creatingChat = false;
        renderAll();
        break;
      case 'select-chat':
        await selectChat(target.dataset.id);
        break;
      case 'delete-chat': {
        e.stopPropagation();
        const id = target.dataset.id;
        await api(`/api/chats/${encodeURIComponent(id)}`, { method: 'DELETE' });
        await loadChatsList();
        if (state.activeChatId === id) {
          chatES?.close();
          state.activeChatId = null;
          state.activeChat = null;
          if (state.chats.length > 0) {
            await selectChat(state.chats[0].id);
            return;
          }
          state.creatingChat = true;
        }
        renderAll();
        break;
      }
      case 'stop-chat':
        if (state.activeChat) {
          await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/cancel`, { method: 'POST' });
          state.chatGenerating = false;
          renderMainStage();
        }
        break;
      case 'edit-context': {
        const modal = document.getElementById('modal-root');
        const c = state.activeChat;
        modal.innerHTML = `<form id="form-context" class="modal-card" data-chat="${escapeHTML(c.id)}">
          <h3>Контекст чата</h3>
          <div class="modal-body">${contextField('edit', c)}</div>
          <div class="modal-actions">
            <button type="button" class="btn" data-action="close-modal">Отмена</button>
            <button class="btn btn-primary" type="submit">Сохранить</button>
          </div></form>`;
        restoreDrafts(c.id, state.activeRun?.id);
        modal.classList.remove('hidden');
        modal.querySelector('textarea').focus();
        break;
      }
      case 'open-promote-modal':
        openPromoteModal();
        break;
      case 'close-modal':
        document.getElementById('modal-root')?.classList.add('hidden');
        break;
      case 'jump-run':
        state.tab = 'runs';
        await loadRunsList();
        await selectRun(target.dataset.id);
        break;
      case 'jump-chat':
        state.tab = state.sidebarTab = 'chats';
        await loadChatsList();
        await selectChat(target.dataset.id);
        break;
      case 'preset-curator': {
        const form = target.closest('form');
        if (!form) break;
        const personaSel = form.querySelector('#chat-persona');
        const autonomySel = form.querySelector('#chat-autonomy');
        const effortSel = form.querySelector('#chat-effort');
        const backendSel = form.querySelector('#chat-backend');
        const modelSel = form.querySelector('#chat-model');
        const curatorPersona = state.catalog.personas.find((x) => x.id === 'curator');
        const tiers = getActiveProfileTiers();
        const frontier = tiers && tiers.frontier;
        if (frontier && backendSel && Array.from(backendSel.parentElement.querySelector('template').content.querySelectorAll('option')).some((o) => o.value === frontier.backend)) {
          setPickerValue(backendSel, frontier.backend);
          state.chatExplicitBackend = frontier.backend;
          if (modelSel) {
            const preferredModel = frontier.model || defaultModelForBackend(frontier.backend);
            replaceOptions(modelSel, renderBackendModelOptionsHTML(frontier.backend, preferredModel));
            state.chatExplicitModel = modelSel.value;
          }
        }
        if (personaSel && curatorPersona) {
          setPickerValue(personaSel, 'curator');
        }
        if (autonomySel) {
          setPickerValue(autonomySel, 'full-auto');
        }
        if (effortSel) {
          setPickerValue(effortSel, 'high');
        }
        const targetSkills = new Set(['harness-meta', ...((curatorPersona && curatorPersona.suggested_skills) || [])]);
        form.querySelectorAll('input[name="chat-skill"]').forEach((cb) => {
          cb.checked = targetSkills.has(cb.value);
        });
        syncCuratorPresetButton(form);
        break;
      }
      case 'new-run':
        state.tab = state.sidebarTab = 'runs';
        state.creatingRun = true;
        renderAll();
        break;
      case 'cancel-new-run':
        if (state.activeRunId && !runES) return selectRun(state.activeRunId);
        state.creatingRun = false;
        renderAll();
        break;
      case 'select-run':
        await selectRun(target.dataset.id);
        break;
      case 'delete-run': {
        e.stopPropagation();
        const id = target.dataset.id;
        await api(`/api/runs/${encodeURIComponent(id)}`, { method: 'DELETE' });
        await loadRunsList();
        if (state.activeRunId === id) {
          runES?.close();
          state.activeRunId = null;
          state.activeRun = null;
          if (state.runs.length > 0) {
            await selectRun(state.runs[0].id);
            return;
          }
          state.creatingRun = true;
        }
        renderAll();
        break;
      }
      case 'filter-agent':
        state.configure = false;
        if (state.mode === 'graph') setMode('split');
        state.runAgentFilter = target.dataset.agent || 'all';
        state.runMsgTarget = draftTarget(state.activeRunId) || (state.runAgentFilter !== 'all' ? state.runAgentFilter : '');
        renderMainStage();
        break;
      case 'chat-artifact':
        await selectRun(target.dataset.id);
        if (state.tab==='runs' && state.activeRun?.id===target.dataset.id) openArtifact(target.dataset.name);
        break;
      case 'select-artifact':
        openArtifact(target.dataset.name);
        break;
      case 'artifact-doc':
      case 'toggle-artifact-raw':
        state.artifactRawMode = action==='toggle-artifact-raw';
        renderMainStage();
        break;
      case 'copy-artifact':
        if (state.selectedArtifact) {
          await navigator.clipboard?.writeText(state.selectedArtifact.content || '');
          toast(`Артефакт ${state.selectedArtifact.name} скопирован`);
        }
        break;
      case 'run-ctrl': {
        if (!state.activeRun) return;
        const op = target.dataset.op;
        const opLabels = { pause: 'пауза', resume: 'продолжен', wrapup: 'запрос итогового отчёта', stop: 'остановлен' };
        try {
          const updated = await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/${op}`, {
            method: 'POST',
            body: {},
          });
          state.activeRun = { ...state.activeRun, ...updated };
          await loadRunsList();
          toast(`Статус запуска: ${opLabels[op] || op}`);
          renderAll();
        } catch (err) {
          toast(`Ошибка (${op}): ${err.message}`);
        }
        break;
      }
      case 'resolve-perm-full-access': {
        const scope = target.dataset.scope;
        const targetId = target.dataset.target;
        const agentId = target.dataset.agent;
        const reqId = target.dataset.req;
        try {
          if (scope === 'chat') {
            const updated = await api(`/api/chats/${encodeURIComponent(targetId)}/model`, {
              method: 'POST',
              body: { autonomy: 'full-auto' },
            });
            if (state.activeChat && state.activeChat.id === targetId) {
              state.activeChat = { ...state.activeChat, ...updated };
            }
            try {
              await api(`/api/chats/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`, {
                method: 'POST',
                body: { allow: true },
              });
            } catch {
              // Already auto-resolved by SetAutonomy
            }
            toast('Запрос одобрен, для чата включён полный доступ');
          } else {
            const updated = await api(`/api/runs/${encodeURIComponent(targetId)}/autonomy`, {
              method: 'POST',
              body: { autonomy: 'full-auto', agent_id: '' },
            });
            if (state.activeRun && state.activeRun.id === targetId) {
              state.activeRun = { ...state.activeRun, ...updated };
            }
            try {
              await api(`/api/runs/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`, {
                method: 'POST',
                body: { agent_id: agentId, allow: true },
              });
            } catch {
              // Already auto-resolved by SetRunAutonomy
            }
            toast('Запрос одобрен, для всей команды включён полный доступ');
          }
          renderMainStage();
        } catch (err) {
          toast(`Ошибка разрешения: ${err.message}`);
        }
        break;
      }
      case 'resolve-perm': {
        const scope = target.dataset.scope;
        const targetId = target.dataset.target;
        const agentId = target.dataset.agent;
        const reqId = target.dataset.req;
        const allow = target.dataset.allow === '1';
        const url = scope === 'chat'
          ? `/api/chats/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`
          : `/api/runs/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`;
        try {
          await api(url, { method: 'POST', body: { agent_id: agentId, allow } });
          toast(allow ? 'Действие разрешено' : 'Действие отклонено');
        } catch (err) {
          toast(`Ошибка разрешения: ${err.message}`);
        }
        break;
      }
      case 'reply-ask-user': {
        if (!state.activeRun) return;
        const agentId = target.dataset.agent;
        const input = target.closest('.ask-reply').querySelector('input');
        const clear = submitted(input);
        const text = input ? input.value.trim() : '';
        if (!text) return;
        try {
          await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/messages`, {
            method: 'POST',
            body: { target_agent_id: agentId, text, interrupt: false },
          });
          clear();
          toast(`Ответ отправлен @${agentId}`);
        } catch (err) {
          toast(`Ошибка отправки ответа: ${err.message}`);
        }
        break;
      }
      case 'lib-kind':
        selectLibraryEntity(target.dataset.kind, null);
        renderAll();
        break;
      case 'select-entity':
        selectLibraryEntity(state.libraryKind, target.dataset.id);
        renderAll();
        break;
      case 'new-entity':
        state.creatingEntity = true;
        state.selectedEntityId = null;
        state.editorId = '';
        state.editorContent = starterTemplateForKind(state.libraryKind);
        state.validationResult = null;
        renderAll();
        break;
      case 'validate-entity': {
        syncEditorFromDOM();
        try {
          state.validationResult = await api('/api/catalog/validate', {
            method: 'POST',
            body: {
              kind: state.libraryKind,
              id: state.editorId.trim(),
              content: state.editorContent,
            },
          });
          renderMainStage();
        } catch (err) {
          toast(`Ошибка проверки: ${err.message}`);
        }
        break;
      }
      case 'save-entity': {
        syncEditorFromDOM();
        const id = state.editorId.trim();
        if (!id) {
          toast('Укажите ID (slug) строчными латинскими буквами');
          return;
        }
        try {
          const res = await api('/api/catalog/upsert', {
            method: 'POST',
            body: {
              kind: state.libraryKind,
              id,
              content: state.editorContent,
            },
          });
          toast(`Сохранено: ${kindMeta(state.libraryKind).singular.toLowerCase()} «${id}»`);
          await loadCatalog();
          selectLibraryEntity(state.libraryKind, id);
          state.validationResult = { valid: (res.issues || []).length === 0, issues: res.issues || [] };
          renderAll();
        } catch (err) {
          if (err.data && Array.isArray(err.data.issues)) {
            state.validationResult = { valid: false, issues: err.data.issues };
            renderMainStage();
          } else {
            toast(`Ошибка сохранения: ${err.message}`);
          }
        }
        break;
      }
      default:
        break;
    }
  });

  // Change delegation (e.g., team preview on run form, persona suggested skills, & live autonomy selectors)
  document.addEventListener('change', async (e) => {

    if (e.target.name === 'team_id') {
      e.target.form.querySelector('.builder').innerHTML = builder(state.catalog.teams.find(t => t.id === e.target.value));
    }
    if (e.target.dataset.field === 'backend') {
      e.target.closest('.role').querySelector('[data-field=model]').closest('label').outerHTML = models(e.target.value);
    }
    if (e.target.form?.id==='form-create-run') previewLaunch();
    if (e.target && e.target.id === 'chat-backend') {
      const nextBackend = e.target.value || 'agy';
      state.chatExplicitBackend = nextBackend;
      state.chatExplicitModel = defaultModelForBackend(nextBackend);
      const modelSel = document.getElementById('chat-model');
      if (modelSel) {
        replaceOptions(modelSel, renderBackendModelOptionsHTML(nextBackend, state.chatExplicitModel));
      }
    }
    if (e.target && e.target.id === 'chat-model') {
      if (e.target.value === '__custom__') {
        const custom = window.prompt('Введите ID модели:', state.chatExplicitModel || '');
        const bk = document.getElementById('chat-backend')?.value || state.chatExplicitBackend || 'agy';
        if (custom && custom.trim()) {
          state.chatExplicitModel = custom.trim();
        }
        replaceOptions(e.target, renderBackendModelOptionsHTML(bk, state.chatExplicitModel || defaultModelForBackend(bk)));
      } else {
        state.chatExplicitModel = e.target.value;
      }
    }
    if (e.target && e.target.id === 'live-chat-backend') {
      const nextBackend = e.target.value || 'agy';
      const liveModelSel = document.getElementById('live-chat-model');
      if (liveModelSel) {
        const nextModel = (state.activeChat && state.activeChat.backend === nextBackend)
          ? state.activeChat.model
          : defaultModelForBackend(nextBackend);
        replaceOptions(liveModelSel, renderBackendModelOptionsHTML(nextBackend, nextModel));
      }
    }
    if (e.target && e.target.id === 'live-chat-model') {
      if (e.target.value === '__custom__') {
        const bk = document.getElementById('live-chat-backend')?.value || (state.activeChat && state.activeChat.backend) || 'agy';
        const fallback = (state.activeChat && state.activeChat.model) || defaultModelForBackend(bk);
        const custom = window.prompt('Введите ID модели:', fallback);
        const chosen = (custom && custom.trim()) ? custom.trim() : fallback;
        replaceOptions(e.target, renderBackendModelOptionsHTML(bk, chosen));
      }
    }
    if (['live-chat-model', 'live-chat-effort', 'live-chat-backend'].includes(e.target.id)) {
      if (!state.activeChat) return;
      const backend = document.getElementById('live-chat-backend')?.value || '';
      const model = document.getElementById('live-chat-model')?.value || '';
      const effort = document.getElementById('live-chat-effort')?.value || '';
      try {
        const updated = await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/model`, {
          method: 'POST',
          body: { backend, model, effort },
        });
        state.activeChat = { ...state.activeChat, ...updated };
        await loadChatsList();
        toast(`Модель изменена: ${updated.backend} / ${updated.model}`);
        renderSidebar();
      } catch (err) {
        toast(`Ошибка смены модели: ${err.message}`);
      }
    }
    if (e.target && e.target.id === 'chat-persona') {
      const form = e.target.closest('form');
      const p = state.catalog.personas.find((x) => x.id === e.target.value);
      const suggested = Array.isArray(p?.suggested_skills) ? p.suggested_skills : [];
      document.querySelectorAll('input[name="chat-skill"]').forEach((cb) => {
        cb.checked = suggested.includes(cb.value);
      });
      const autonomySel = document.getElementById('chat-autonomy');
      if (autonomySel) {
        setPickerValue(autonomySel, p?.default_autonomy
          ? normalizeAutonomyUI(p.default_autonomy)
          : getSystemDefaultAutonomy());
      }
      const effortSel = document.getElementById('chat-effort');
      if (effortSel && p?.default_effort) {
        setPickerValue(effortSel, p.default_effort);
      }
      if (form) syncCuratorPresetButton(form);
    }
    if (e.target && (['chat-autonomy', 'chat-effort'].includes(e.target.id) || e.target.name === 'chat-skill')) {
      const form = e.target.closest('form');
      if (form) syncCuratorPresetButton(form);
    }
    if (e.target && e.target.id === 'live-chat-autonomy' && state.activeChat) {
      const chosen = e.target.value;
      try {
        const updated = await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/model`, {
          method: 'POST',
          body: { autonomy: chosen },
        });
        state.activeChat = { ...state.activeChat, ...updated };
        await loadChatsList();
        toast(`Доступ чата: ${formatAutonomyBadge(updated.autonomy)}`);
        renderAll();
      } catch (err) {
        toast(`Ошибка смены доступа: ${err.message}`);
      }
    }
    if (e.target && e.target.id === 'live-run-autonomy' && state.activeRun) {
      const chosen = e.target.value;
      if (!chosen || chosen === 'mixed') return;
      try {
        const updated = await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/autonomy`, {
          method: 'POST',
          body: { autonomy: chosen, agent_id: '' },
        });
        state.activeRun = { ...state.activeRun, ...updated };
        await loadRunsList();
        toast(`Доступ команды: ${formatAutonomyBadge(chosen)}`);
        renderAll();
      } catch (err) {
        toast(`Ошибка смены доступа: ${err.message}`);
      }
    }
    if (e.target && e.target.id === 'run-msg-target') {
      state.runMsgTarget = e.target.value || '';
    }
  });

  // Enter-to-send in Single Chat and Team Room composers (Shift+Enter for newline)
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && !e.isComposing && !e.defaultPrevented && !document.querySelector('dialog[open]')) {
      const modal = document.getElementById('modal-root');
      if (!modal.classList.contains('hidden')) modal.classList.add('hidden');
      else if (document.querySelector('.artifacts-pane')) {
        setMode(state.prevMode);
        renderMainStage();
        document.querySelector('[data-mode=artifacts]')?.focus();
      }
    }
    if (e.target && e.target.id === 'chat-input' && e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      document.getElementById('form-send-chat')?.requestSubmit();
    }
    if (e.target && e.target.id === 'run-msg-input' && e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      document.getElementById('form-send-run-msg')?.requestSubmit();
    }
  });

  // Form submit delegation
  document.addEventListener('submit', async (e) => {
    const form = e.target;
    if (!form || !form.id) return;
    e.preventDefault();

    if (form.id === 'form-context') {
      const id = form.dataset.chat;
      const clear = submitted(form.elements.context_paths);
      try {
        const chat = await api(`/api/chats/${encodeURIComponent(id)}/context`, {
          method: 'POST', body: {context_paths: contextPaths(new FormData(form))},
        });
        clear();
        form.closest('#modal-root')?.classList.add('hidden');
        if (state.activeChatId === id) {
          state.activeChat = chat;
          renderMainStage();
        }
      } catch (err) {
        toast(`Ошибка контекста: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-create-chat') {
      const clearPaths = submitted(form.elements.context_paths);
      const fd = new FormData(form);
      const skills = Array.from(form.querySelectorAll('input[name="chat-skill"]:checked')).map((el) => el.value);
      const clear = submitted(form.querySelector('#chat-initial-prompt'));
      const initialPrompt = String(fd.get('initial_prompt') || '').trim();
      const payload = {
        backend: String(fd.get('backend') || ''),
        model: String(fd.get('model') || ''),
        effort: String(fd.get('effort') || ''),
        persona_id: String(fd.get('persona_id') || ''),
        autonomy: String(fd.get('autonomy') || ''),
        context_paths: contextPaths(fd),
        cwd: String(fd.get('cwd') || '').trim(),
        skills,
      };
      try {
        const created = await api('/api/chats', { method: 'POST', body: payload });
        if (initialPrompt) {
          await api(`/api/chats/${encodeURIComponent(created.id)}/messages`, {
            method:'POST',body:{text:initialPrompt},
          });
        }
        clearPaths();
        clear();
        await loadChatsList();
        await selectChat(created.id);
      } catch (err) {
        toast(`Ошибка создания чата: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-send-chat') {
      if (!state.activeChat || state.chatGenerating) return;
      const input = document.getElementById('chat-input');
      const text = input ? input.value.trim() : '';
      if (!text) return;
      const chatId = state.activeChat.id;
      const clear = submitted(input);
      follow();
      state.chatGenerating = true;
      try {
        await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/messages`, {
          method: 'POST',
          body: { text },
        });
        clear();
      } catch (err) {
        if (state.activeChatId !== chatId) return toast(err.message);
        state.chatGenerating = false;
        toast(`Ошибка отправки: ${err.message}`);
        renderMainStage();
      }
      return;
    }

    if (form.id === 'configure') {
      const runId = state.activeRun.id;
      const id = state.runAgentFilter;
      const path = '/api/runs/' + encodeURIComponent(runId);
      try {
        await api(path+'/members/'+encodeURIComponent(id), {method:'POST',body:overrides(form)[id]});
        const latest = await api(path+'?events=0');
        if (state.activeRunId === runId) {
          state.activeRun = latest;
          if (state.runAgentFilter !== id || state.tab !== 'runs' || state.creatingRun) return;
          state.configure = false;
          toast(`Обновлена роль @${id}`);
          renderMainStage();
        }
      } catch (err) { toast(err.message); }
      return;
    }
    if (form.id === 'form-promote-chat') {
      if (!state.activeChat) return;
      const clearPaths = submitted(form.elements.context_paths);
      const fd = new FormData(form);
      const unattended = form.querySelector('input[name="unattended"]')?.checked || false;
      try {
        const runRec = await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/promote`, {
          method: 'POST',
          body: {
            member_overrides: overrides(form),
            team_id: String(fd.get('team_id') || ''),
            goal: String(fd.get('goal') || ''),
            context_paths: contextPaths(fd),
            cwd: String(fd.get('cwd') || ''),
            autonomy: String(fd.get('autonomy') || ''),
            unattended,
          },
        });
        clearPaths();
        document.getElementById('modal-root')?.classList.add('hidden');
        toast(`Чат передан команде (${runRec.id})`);
        state.tab = 'runs';
        await loadRunsList();
        await selectRun(runRec.id);
      } catch (err) {
        toast(`Ошибка передачи команде: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-create-run') {
      const clearPaths = submitted(form.elements.context_paths);
      const fd = new FormData(form);
      const maxTurnsVal = Number(fd.get('max_total_turns') || 0);
      const unattendedChecked = document.getElementById('run-unattended')?.checked;
      const body = {
        member_overrides: overrides(form),
        team_id: String(fd.get('team_id') || ''),
        goal: String(fd.get('goal') || '').trim(),
        context_paths: contextPaths(fd),
        cwd: String(fd.get('cwd') || '').trim(),
        autonomy: String(fd.get('autonomy') || ''),
        max_wall_time: String(fd.get('max_wall_time') || '').trim(),
        max_total_turns: maxTurnsVal > 0 ? maxTurnsVal : 0,
      };
      if (unattendedChecked) {
        body.unattended = true;
      }
      try {
        const clear = submitted(form.querySelector('#run-goal'));
        const runRec = await api('/api/runs', { method: 'POST', body });
        clearPaths();
        clear();
        await loadRunsList();
        await selectRun(runRec.id);
      } catch (err) {
        toast(`Ошибка запуска: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-send-run-msg') {
      if (!state.activeRun) return;
      const targetAgent = document.getElementById('run-msg-target')?.value || '';
      const input = document.getElementById('run-msg-input');
      const interruptEl = document.getElementById('run-msg-interrupt');
      const interrupt = Boolean(interruptEl && !interruptEl.disabled && interruptEl.checked);
      const text = input ? input.value.trim() : '';
      if (!text) return;
      const clear = submitted(input);
      follow();
      const runId = state.activeRun.id;
      const wasActive = isActivelyExecutingRunStatus(state.activeRun.status);
      try {
        await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/messages`, {
          method: 'POST',
          body: { target_agent_id: targetAgent, text, interrupt },
        });
        clear();
        if (state.activeRunId !== runId) return;
        if (!wasActive) {
          const latest = await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}?events=0`);
          if (state.activeRun && state.activeRun.id === latest.id) {
            state.activeRun = latest;
            state.runArtifacts = latest.artifacts || [];
          }
          await loadRunsList();
          renderAll();
          toast(`Запуск продолжен → @${targetAgent}`);
        } else {
          toast(`Сообщение отправлено @${targetAgent}`);
        }
      } catch (err) {
        toast(`Ошибка отправки сообщения: ${err.message}`);
      }
    }
  });
}

function syncCuratorPresetButton(form) {
  const btn = form?.querySelector('[data-action="preset-curator"]');
  if (!btn) return;
  const personaVal = form.querySelector('#chat-persona')?.value || '';
  const autonomyVal = form.querySelector('#chat-autonomy')?.value || '';
  const effortVal = form.querySelector('#chat-effort')?.value || '';
  const hasMeta = Boolean(form.querySelector('input[name="chat-skill"][value="harness-meta"]')?.checked);
  const active = personaVal === 'curator' && autonomyVal === 'full-auto' && effortVal === 'high' && hasMeta;
  btn.setAttribute('aria-pressed', String(active));
  const actionEl = btn.querySelector('.curator-preset-action');
  if (actionEl) {
    actionEl.textContent = active ? 'Активен ✓' : 'Применить';
  }
}

function syncEditorFromDOM() {
  const idInput = document.getElementById('lib-entity-id');
  const contentArea = document.getElementById('lib-editor-content');
  if (idInput) state.editorId = idInput.value;
  if (contentArea) state.editorContent = contentArea.value;
}

document.addEventListener('DOMContentLoaded', init);

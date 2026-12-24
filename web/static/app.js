import {initMarkdownEnhancer} from './views/md-enhance.js';
import {connectChatSSE, connectRunSSE} from './session-streams.js';
import {fragment, patch} from './views/patch.js';
import {syncUpgrade, refreshUpgrade, previousView, notifyCLIActivity} from './upgrade.js';
import {contextField} from './views/context.js';
import {roleMetrics} from './views/metrics.js';
import {saveDrafts, restoreDrafts, draftTarget} from './views/drafts.js';
import {restoreHistoryPosition, attachFeed, isFollowing, keepFollowing} from './views/stream.js';
import {picker, replaceOptions} from './views/picker.js';
import {sessions, indicator, bindCommands} from './views/navigation.js';
import {escapeHTML} from './markdown.js';
import {state, effortNames, api, toast, parsePayload, formatAutonomyBadge} from './api.js';
import {renderCreateChatForm, renderActiveChatView, renderSpawnedRunCard} from './views/chat.js';
import {renderRunFeed} from './views/runs.js';
import {schedulePreview, getLibraryList, renderLibraryView, kindMeta} from './views/library.js';
import {teamSheet, GraphSummary} from './graph.js';
import {builder, overrides} from './views/role_builder.js';
import {renderQuotas} from './views/quotas.js';
import {renderInsights} from './views/insights.js';
import {stored, remember} from './views/appearance.js';
import {closePeek} from './views/peek.js';
import {bindSubmissions} from './submissions.js';
import {bindActions} from './actions.js';
import {tickRunTimer, renderTeamRoomView, renderRunKPIs, roleSummary,
  renderArtifacts, renderRunActions, composerLabels, isActivelyExecutingRunStatus} from './views/room.js';

const quotaButton = document.querySelector('#btn-refresh-quota');
const quotaStatus = document.querySelector('#quota-status');
let quotaTimer;
let quotaMinutes = 0;
let lastQuotaAttempt = null;
state.traffic=new Map();
let globalES = null;
let session = new AbortController();
let connected = false;

let artifactGeneration = 0;
function closeSessionStreams() {
  artifactGeneration++;
  session.abort();
  session = new AbortController();
  connected = false;
}

const unattendedHint = 'Автономный режим (для ночных запусков): внешние запросы разрешений отклоняются автоматически, агенты принимают решения без ожидания вашего ответа.';

let refreshDebounceId = null, refreshPending = false;
let catalogDirty = false, dirtyRuns = new Set();

async function refreshLists() {
  const catalog = catalogDirty, runs = dirtyRuns;
  catalogDirty = false;
  dirtyRuns = new Set();
  refreshPending = false;
  try {
    if (catalog) await loadCatalog();
    await Promise.all([loadChatsList(), loadRunsList()]);
    renderSidebar();
    if (runs.size && state.tab === 'chats' && !state.creatingChat && state.activeChat) {
      for (const card of document.querySelectorAll('#chat-stream [data-spawned-run]')) {
        const runId = card.dataset.spawnedRun;
        if (!runs.has(runId)) continue;
        const event = state.chatEvents.find(e => ['chat_spawned_run','chat_promoted_to_team'].includes(e.type)
          && parsePayload(e).run_id === runId);
        if (!event) continue;
        const p = parsePayload(event);
        patch(card, fragment(renderSpawnedRunCard({
          runId, teamId: p.team_id, teamName: p.team_name, goal: p.goal, status: p.status,
        })));
      }
      keepFollowing();
    }
  } finally {
    refreshDebounceId = refreshPending ? setTimeout(refreshLists, 220) : null;
  }
}

// --- Bootstrap & Global Sync ---

async function init() {
  initMarkdownEnhancer();
  const navigation = {
    selectChat, selectRun, loadChatsList, loadRunsList, renderAll, renderMainStage,
    currentSession: () => session,
  };
  bindActions({
    ...navigation,
    closeSessionStreams, renderSidebar, refreshQuota, setMode, expandGoal,
    previewLaunch, openPromoteModal, openArtifact, loadCatalog, moveRunWindow,
    isConnected: () => connected,
    saveQuotaInterval(value) {
      setQuotaInterval(value);
      remember('quota.auto', String(quotaMinutes));
    },
  });
  bindSubmissions(navigation);
  bindCommands({
    openRun: selectRun,
    openChat: selectChat,
    async openFile(id, name) {
      if (state.activeRunId !== id || state.tab !== 'runs' || state.creatingRun || !connected) {
        if (!await selectRun(id)) return;
      }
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
  if (view?.tab === 'library' || view?.tab === 'insights') {
    state.tab = view.tab;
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
    if (ev.type === 'daemon_upgrade_status') {
      syncUpgrade(ev.payload);
      notifyCLIActivity();
      return;
    }
    if (ev.type === 'catalog_updated') {
      const p = parsePayload(ev);
      notifyCLIActivity();
      Promise.all([loadSystemStatus(), loadCatalog()]).then(() => {
        if ((state.tab === 'chats' && (state.creatingChat || state.activeChat)) ||
            (state.tab === 'runs' && state.creatingRun) ||
            state.tab === 'insights') {
          renderMainStage();
        }
      });
      if (p.reason === 'cli_updated' && p.backend) {
        const ver = p.version ? ` (${p.version})` : '';
        toast(`Каталог моделей обновлён после обновления ${p.backend}${ver}`);
      }
      return;
    }
    if ([
      'chat_message_started', 'user_message', 'assistant_message', 'turn_started', 'turn_completed',
      'turn_failed', 'turn_cancelled', 'turn_cancelled_or_failed',
      'run_started', 'run_completed', 'run_failed', 'run_stopped',
    ].includes(ev.type)) {
      notifyCLIActivity();
    }

    if (ev.type==='artifact_updated') chatBoards.delete(ev.target_id);
    if (ev.scope==='run' && ['message_queued','message_delivered','turn_completed','turn_cancelled_or_failed'].includes(ev.type) && state.tab==='chats') {
      const card=document.querySelector(`[data-spawned-run="${CSS.escape(ev.target_id)}"]`);
      const run=state.runs.find(r=>r.id===ev.target_id);
      if (card && run) {
        const recent = state.traffic.get(run.id) || new GraphSummary();
        recent.append(ev);
        state.traffic.delete(run.id);
        state.traffic.set(run.id, recent);
        if (state.traffic.size > 64) state.traffic.delete(state.traffic.keys().next().value);
        card.querySelector('.mini-sheet').innerHTML=teamSheet(state.catalog.teams.find(t=>t.id===run.team_id),run,recent,null,true);
      }
    }
    // Debounce sidebar list refreshes on state transitions
    const importantTypes = new Set([
      'session_info', 'assistant_message', 'turn_failed', 'chat_promoted_to_team',
      'chat_spawned_run', 'curator_run_update', 'system_notice',
      'member_added', 'member_removed', 'topology_updated',
      'run_started', 'member_updated', 'turn_started', 'turn_completed', 'run_continued', 'run_waiting_user', 'run_wrapping_up', 'run_paused', 'run_resumed',
      'run_completed', 'run_failed', 'run_stopped', 'agent_asked_user',
      'autonomy_updated', 'meta_entity_upserted', 'meta_entity_deleted',
    ]);
    if (importantTypes.has(ev.type)) {
      refreshPending = true;
      catalogDirty ||= ev.type === 'meta_entity_upserted' || ev.type === 'meta_entity_deleted';
      if (ev.scope === 'run') dirtyRuns.add(ev.target_id);
      // Fixed window from the first event. Serialize refreshes on slow disks.
      if (!refreshDebounceId) refreshDebounceId = setTimeout(refreshLists, 220);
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
  if (state.tab === 'insights') return renderInsights(stage);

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
      // Status and permission events rebuild the stage. Reconcile assistant
      // bodies by turn so completed diagrams and expanded code survive too.
      const bodies = new Map();
      if (sameChat) {
        for (const body of stage.querySelectorAll('#chat-stream [data-turn] > .md-body')) {
          bodies.set(body.parentElement.dataset.turn, body);
        }
      }
      stage.innerHTML = renderActiveChatView();
      if (bodies.size) {
        for (const fresh of stage.querySelectorAll('#chat-stream [data-turn] > .md-body')) {
          const body = bodies.get(fresh.parentElement.dataset.turn);
          if (body) {
            patch(body, fresh);
            fresh.replaceWith(body);
          }
        }
      }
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
      const canvasOffset = [canvas?.scrollLeft || 0, canvas?.scrollTop || 0];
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

      if (sameRun) room.querySelector('.canvas')?.scrollTo(...canvasOffset);

      // Keep local edits and scroll positions while SSE updates the run snapshot.
      if (sameRun && config?.querySelector('[data-role]')?.dataset.role === state.runAgentFilter) {
        const nextConfig = stage.querySelector('#configure');
        if (nextConfig?.querySelector('[data-role]') &&
            config.querySelector('[data-action="remove-run-member"]').disabled ===
            nextConfig.querySelector('[data-action="remove-run-member"]').disabled) {
          config.querySelector('.role-metrics')?.replaceWith(nextConfig.querySelector('.role-metrics'));
          nextConfig.replaceWith(config);
        }
      }
      room.querySelector('.artifacts-tabs [aria-pressed=true]')?.scrollIntoView({block:'nearest', inline:'nearest'});
      if (viewer && sameRun && previousArtifact === state.selectedArtifactName) {
        stage.querySelector('.artifact-viewer-body')?.scrollTo(0,viewer);
      }
      if (sameRun && openPicker && !openPicker.isConnected && openPicker.firstElementChild.id &&
          openPicker.firstElementChild.id !== 'run-msg-target') {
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
  const generation = session;
  state.tab = state.sidebarTab = 'chats';
  state.creatingChat = false;
  state.activeChatId = chatId;
  try {
    const detail = await api(`/api/chats/${encodeURIComponent(chatId)}`, {signal:session.signal});
    if (generation !== session || state.tab !== 'chats' || state.activeChatId !== chatId) return;
    state.activeChat = detail;
    state.chatEvents = detail.events || [];
    state.chatGenerating = Boolean(detail.active);
    renderAll();

    const maxSeq = detail.last_seq ?? state.chatEvents.at(-1)?.seq ?? 0;
    connectChatSSE(chatId, maxSeq, session.signal, {
      renderSidebar, renderMainStage, loadChatsList, loadRunsList, loadCatalog,
    });
    connected = true;
  } catch (err) {
    if (generation === session) toast(`Не удалось открыть чат: ${err.message}`);
  }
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
  const generation = session;
  state.tab = state.sidebarTab = 'runs';
  Object.assign(state,{creatingRun:false, mode:['graph','stream','artifacts'].includes(stored('mode'))?stored('mode'):'split', prevMode:'split', artWide:false, expanded:false, configure:false});
  state.activeRunId = runId;
  state.runAgentFilter = 'all';
  state.runMsgTarget = draftTarget(runId) || '';
  try {
    const detail = await api(`/api/runs/${encodeURIComponent(runId)}?tail_limit=500`, {signal:session.signal});
    if (generation !== session || state.tab !== 'runs' || state.activeRunId !== runId) return;
    state.activeRun = detail;
    state.runArtifacts = detail.artifacts || [];
    state.runEvents = detail.events || [];
    state.runOldestSeq = detail.oldest_seq || state.runEvents[0]?.seq || 0;
    state.runHasMore = !!detail.has_more;
    state.runLoadingMore = false;
    state.runWindowStart = null;
    state.runPendingSeq = 'pending_questions' in detail ? detail.last_seq : 0;
    state.runPendingQuestions = detail.pending_questions || [];
    state.runPendingPermissions = detail.pending_permissions || [];

    state.selectedArtifact = null;
    state.artifactRawMode = false;
    if (state.runArtifacts.length > 0) {
      const keep = state.runArtifacts.find((a) => a.name === state.selectedArtifactName) || state.runArtifacts[0];
      await loadArtifactContent(runId, keep.name, false);
    } else {
      state.selectedArtifactName = null;
      state.selectedArtifact = null;
    }

    if (generation !== session || state.activeRun !== detail || state.tab !== 'runs' || state.activeRunId !== runId || state.creatingRun) return;
    renderAll();
    connectRunSSE(runId, detail.last_seq ?? state.runEvents.at(-1)?.seq ?? 0, session.signal, {
      renderMainStage, updateRoomStatus, updateRoomMetrics, paintRunFeed, loadArtifactContent,
    });
    connected = true;
    return true;
  } catch (err) {
    if (generation === session) toast(`Не удалось открыть запуск: ${err.message}`);
  }
}

// Internal tool progress and token deltas belong only to the role log.
// Count neither against the shared feed's window, even on long SSE bursts.
const roomEvents = new WeakMap();
const internalTypes = new Set(['thought_delta','text_delta','tool_call','tool_call_update','usage_update']);
function feedEvents(filter) {
  const events = state.runEvents;
  let indexes = roomEvents.get(events);
  if (!indexes) {
    indexes = new Map();
    roomEvents.set(events,indexes);
  }
  let index = indexes.get(filter);
  if (!index) {
    index = {cursor:0, visible:[]};
    indexes.set(filter,index);
  }
  while (index.cursor < events.length) {
    const event = events[index.cursor++];
    if (filter === 'all') {
      if (!internalTypes.has(event.type)) index.visible.push(event);
    } else if (event.agent_id === filter || event.type === 'run_continued' ||
        event.type === 'permission_resolved' ||
        (['message_queued','user_message'].includes(event.type) &&
          [parsePayload(event).to,parsePayload(event).from].includes(filter))) {
      index.visible.push(event);
    }
  }
  return index.visible;
}

const liveSize = 600;
const pageSize = 300;
const historySize = liveSize + pageSize;

const pendingObserved = new WeakSet();
function syncPendingOverflow(tray) {
  if (!tray) return;
  const update = () => {
    tray.classList.toggle('has-more-below', !tray.hidden && tray.scrollHeight - tray.clientHeight - tray.scrollTop > 4);
  };
  if (!pendingObserved.has(tray)) {
    pendingObserved.add(tray);
    tray.addEventListener('scroll', update, {passive: true});
    if (typeof ResizeObserver === 'function') new ResizeObserver(update).observe(tray);
  }
  update();
  requestAnimationFrame(update);
}

function paintRunFeed(feed) {
  if (!feed) return;
  const filter = feed.id === 'run-feed-stream' ? state.runAgentFilter : 'all';
  const main = feed.id === 'run-feed-stream';
  const events = feedEvents(filter);
  const history = main && state.runWindowStart != null;
  const start = history ? state.runWindowStart : Math.max(0,events.length-liveSize);
  const end = history ? start+historySize : events.length;
  feed.dataset.newer = String(end < events.length);
  feed.dataset.earlier = String(start > 0);
  feed.dataset.start = start;
  renderRunFeed(feed,state.activeRun,events.slice(start,end),filter);
  if (main) {
    const tray = feed.parentElement.querySelector('.pending-run');
    const mounted = new Set([...feed.querySelectorAll('[data-req]')].map(el=>el.dataset.req));
    const questions = new Set([...feed.querySelectorAll('.ask-reply-input')].map(el=>el.dataset.seq));
    const pending = [
      ...state.runPendingPermissions.filter(p=>!mounted.has(p.request_id))
        .map(p=>({...p,type:'permission_requested',payload:p})),
      ...state.runPendingQuestions.filter(p=>!questions.has(String(p.seq)))
        .map(p=>({...p,type:'agent_asked_user',payload:p})),
    ].sort((a,b)=>a.seq-b.seq);
    tray.hidden = !pending.length;
    renderRunFeed(tray,state.activeRun,pending,'all');
    syncPendingOverflow(tray);
    if (tray.querySelector('.ask-reply-input:not([data-draft])')) restoreDrafts(null,state.activeRun.id,tray);
  }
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

async function loadArtifactContent(runId, name, rerender = true) {
  const request = ++artifactGeneration;
  state.selectedArtifactName = name;
  const artifact = await api(`/api/runs/${encodeURIComponent(runId)}/artifacts/${encodeURIComponent(name)}`, {signal:session.signal}).catch(() => null);
  if (request !== artifactGeneration || state.activeRunId !== runId || state.selectedArtifactName !== name) return;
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

document.addEventListener('DOMContentLoaded', init);

async function moveRunWindow(button, earlier) {
  if (state.runLoadingMore) return;
  const generation = session;
  const feed = button.closest('#run-feed-stream');
  const id = state.activeRunId;
  state.runLoadingMore = true;
  button.disabled = true;
  try {
    const page = earlier && !Number(feed.dataset.start)
      ? await api(`/api/runs/${encodeURIComponent(id)}/events_page?before_seq=${Number(state.runOldestSeq)}&limit=${pageSize}`,
          {signal:generation.signal})
      : null;
    if (generation !== session || !button.isConnected) return;
    const height = feed.scrollHeight;
    const top = feed.scrollTop;
    const anchor = earlier ? feed.children[1] : button.previousElementSibling;
    const y = anchor?.getBoundingClientRect().top;
    let start = Number(feed.dataset.start);
    if (page) {
      const older = page.events || [];
      const previousLength = feedEvents(state.runAgentFilter).length;
      // Replace the array so the graph and feed rebuild their append-only indexes.
      state.runEvents = older.concat(state.runEvents);
      state.runHasMore = !!page.has_more;
      state.runOldestSeq = page.oldest_seq;
      start += feedEvents(state.runAgentFilter).length - previousLength;
    }
    const total = feedEvents(state.runAgentFilter).length;
    const next = earlier ? Math.max(0,start-pageSize) : start+pageSize;
    state.runWindowStart = next+liveSize >= total ? null : next;
    paintRunFeed(feed);
    // A clipped suffix changes total height too. In that case use the
    // retained boundary card to measure only the inserted/removed prefix.
    const clipped = feed.dataset.newer === 'true';
    const shift = anchor?.isConnected && (clipped || !earlier)
      ? anchor.getBoundingClientRect().top-y : feed.scrollHeight-height;
    restoreHistoryPosition(feed,top+shift);
  } catch (err) {
    if (generation === session) toast(err.message);
  } finally {
    if (generation === session) state.runLoadingMore = false;
    button.disabled = false;
  }
}

import {workspacePaths} from './context.js';
import {roleMetrics} from './metrics.js';
import {picker} from './picker.js';
import {sessionCode, indicator} from './navigation.js';
import {escapeHTML, renderMarkdown} from '../markdown.js';
import {state, formatDuration, normalizeAutonomyUI, isTerminalRunStatus} from '../api.js';
import {graph} from '../graph.js';
import {icon} from '../icons.js';
import {roleCard} from './role_builder.js';
import {splitter} from './panels.js';

export function isActivelyExecutingRunStatus(st) {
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

export function tickRunTimer() {
  if (state.tab !== 'runs' || state.creatingRun || !state.activeRun) return;
  if (!isActivelyExecutingRunStatus(state.activeRun.status)) return;
  const el = document.getElementById('run-elapsed-timer');
  if (el) {
    el.textContent = formatDuration(computeRunElapsedMs(state.activeRun));
  }
}

export function composerLabels(r) {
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

export function renderRunActions(r) {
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

export function renderRunKPIs(r) {
  return `<div class="run-kpis">
        <span>${icon('clock')} <strong id="run-elapsed-timer">${escapeHTML(formatDuration(computeRunElapsedMs(r)))}</strong></span>
        <span><strong>${Number(r.metrics?.total_turns || 0)}</strong> ходов</span>
        <span ${state.roomMetrics?"":"hidden"}><strong>${Number(r.metrics?.total_tool_calls || 0)}</strong> вызовов</span>
        <span ${state.roomMetrics?"":"hidden"}><strong>${Number(r.metrics?.total_tokens || 0).toLocaleString('ru-RU')}</strong> токенов</span>
      </div>`;
}

export function roleSummary(selectedAgentSnap) {
  return `<small>${escapeHTML(selectedAgentSnap.persona_id)} · ${Number(selectedAgentSnap.turns_completed || 0)} ходов · ${Number(selectedAgentSnap.tool_calls || 0)} вызовов</small>`;
}

export function renderArtifacts(r) {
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

export function renderTeamRoomView() {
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

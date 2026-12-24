import {fragment, patch} from './patch.js';
import {contextField, workspacePaths} from './context.js';
import {chatUsage, tokenSummary} from './metrics.js';
import {teamSheet} from '../graph.js';
import {picker} from './picker.js';
import { icon } from '../icons.js';
import { escapeHTML, renderMarkdown } from '../markdown.js';
import { state, effortNames, providerNames, accessNames, getAllAvailableModels, getActiveProfileTiers, defaultModelForBackend, renderBackendModelOptionsHTML, getSystemDefaultAutonomy, normalizeAutonomyUI, isFullAccess, formatAutonomyBadge, formatDuration, toolLabel, statusLabel, parsePayload } from '../api.js';
import { indicator, sessionCode } from './navigation.js';
import { mergeToolResult, renderToolResult, toolExitBadge, hasToolResult } from './tool_output.js';
function options(values, labels, current) {
  return values.map(value => {
    const label = Object.hasOwn(labels, value) ? labels[value] : value;
    return `<option value="${escapeHTML(value)}" ${value === current ? 'selected' : ''}>${escapeHTML(label)}</option>`;
  }).join('');
}

function renderCreateChatForm() {
  const tiers = getActiveProfileTiers();
  const models = getAllAvailableModels();
  const backends = Array.from(new Set(['agy', 'codex', ...models.map((m) => m.backend)].filter(Boolean)));
  const defaultExplicitBackend = (tiers.coder && tiers.coder.backend) || backends[0] || 'agy';
  const activeBackend = state.chatExplicitBackend && backends.includes(state.chatExplicitBackend)
    ? state.chatExplicitBackend
    : defaultExplicitBackend;
  const activeModel = state.chatExplicitModel || defaultModelForBackend(activeBackend);

  const personaOptions = `<option value="">Без персоны (прямой ассистент)</option>` +
    state.catalog.personas.map((p) => `<option value="${escapeHTML(p.id)}">${escapeHTML(p.name)} (${escapeHTML(p.id)})</option>`).join('');

  const skillChips = state.catalog.skills.map((sk) => {
    const isMeta = sk.id === 'harness-meta';
    return `
      <label class="skill-chip ${isMeta ? 'meta-highlight' : ''}" title="${escapeHTML(sk.description)}">
        <input type="checkbox" name="chat-skill" value="${escapeHTML(sk.id)}">
        <span>${escapeHTML(sk.id)}${isMeta ? ' ★' : ''}</span>
      </label>
    `;
  }).join('');

  const hasCurator = state.catalog.personas.some((p) => p.id === 'curator');

  return `
    <div class="stage-scroll">
      <form id="form-create-chat" class="form-container">
        <h2 class="form-title">Новый чат</h2>
        <p class="form-subtitle">Прямой диалог с моделью без накладных расходов координации. Можно подключить любую персону или скиллы (включая <code>harness-meta</code>) и в любой момент передать задачу команде.</p>

        ${hasCurator ? `
          <div class="curator-preset-row">
            <button type="button" class="curator-preset-btn" data-action="preset-curator" aria-pressed="false">
              <span class="curator-preset-icon">${icon('nodes')}</span>
              <span class="curator-preset-text">
                <strong>Режим Куратора (создание и ведение команд)</strong>
                <small>Персона «Куратор команд» · harness-meta · Полный доступ · Высокое</small>
              </span>
              <span class="curator-preset-action">Применить</span>
            </button>
          </div>
        ` : ''}

          <div class="form-grid" style="grid-template-columns: 1fr 1.6fr 1fr;">
            <div class="form-group">
              <label for="chat-backend">Провайдер</label>
              ${picker(`id="chat-backend" name="backend"`, `${options(backends, providerNames, activeBackend)}`, 'Провайдер')}
            </div>
            <div class="form-group">
              <label for="chat-model">Модель</label>
              ${picker(`id="chat-model" name="model" required`, `${renderBackendModelOptionsHTML(activeBackend, activeModel)}`, 'Модель')}
            </div>
            <div class="form-group">
              <label for="chat-effort">Усилие</label>
              ${picker(`id="chat-effort" name="effort"`, `<option value="low">Низкое</option>
                <option value="medium" selected>Среднее</option>
                <option value="high">Высокое</option>
                <option value="xhigh">Максимальное</option>`, 'Усилие')}
            </div>
          </div>

        <div class="form-grid">
          <div class="form-group">
            <label for="chat-persona">Персона (опционально)</label>
            ${picker(`id="chat-persona" name="persona_id"`, `${personaOptions}`, 'Персона')}
          </div>
          <div class="form-group">
            <label for="chat-autonomy">Режим доступа</label>
            ${picker(`id="chat-autonomy" name="autonomy"`, `${options(Object.keys(accessNames), accessNames, getSystemDefaultAutonomy())}`, 'Доступ')}
          </div>
        </div>

        <div class="form-group">
          <label>Скиллы (подключаются read-only к сессии)</label>
          <div class="skills-grid">${skillChips || '<span class="badge">Скиллы не загружены</span>'}</div>
        </div>

        <div class="form-group">
          <label for="chat-cwd">Рабочая папка (Cwd)</label>
          <input id="chat-cwd" name="cwd" type="text" class="mono-input" placeholder="Оставьте пустым для ~/HarnessWorkspaces/YYYY-MM-DD-...">
        </div>
        ${contextField('chat')}

        <div class="form-group">
          <label for="chat-initial-prompt">Первое сообщение (опционально)</label>
          <textarea id="chat-initial-prompt" name="initial_prompt" rows="3" placeholder="Задайте вопрос, обсудите архитектуру или спроектируйте новую команду с harness-meta…"></textarea>
        </div>

        <div style="display:flex;justify-content:flex-end;gap:8px;">
          ${state.chats.length > 0 ? `<button type="button" class="btn" data-action="cancel-new-chat">Отмена</button>` : ''}
          <button type="submit" class="btn btn-primary">Начать чат</button>
        </div>
      </form>
    </div>
  `;
}

const turnDisclosureState = new Map();
let liveTurn, cursor;

function rememberDisclosure(el) {
  const key = el?.dataset.disclosure;
  if (!key) return;
  turnDisclosureState.delete(key);
  turnDisclosureState.set(key, el.open);
  if (turnDisclosureState.size > 1024) turnDisclosureState.delete(turnDisclosureState.keys().next().value);
}
document.addEventListener('toggle',e=>rememberDisclosure(e.target),true);

function disclosure(b,kind,defaultOpen) {
  if (!b.turnKey) return defaultOpen ? 'open' : '';
  const key = b.turnKey + ':' + kind;
  const open = turnDisclosureState.get(key) ?? defaultOpen;
  return `data-disclosure="${escapeHTML(key)}" ${open?'open':''}`;
}

function buildChatBlocks(events,curTurn = null) {
  const blocks = [];
  let seq;

  const ensureTurn = (ts) => {
    if (!curTurn) {
      curTurn = {
        kind: 'assistant_turn',
        turnKey: state.activeChat.id + ':' + seq,
        timestamp: ts,
        thought: '',
        text: '',
        tools: [],
        permissions: [],
        usage: null,
        durationMs: null,
        toolCallsCount: 0,
        error: null,
        completed: false,
      };
      blocks.push(curTurn);
    }
    return curTurn;
  };

  for (const ev of events) {
    seq = ev.seq;
    const p = parsePayload(ev);
    switch (ev.type) {
      case 'user_message':
        curTurn = null;
        blocks.push({ kind: 'user', text: p.text || '', timestamp: ev.timestamp });
        break;
      case 'thought_delta':
        ensureTurn(ev.timestamp).thought += (p.text || '');
        break;
      case 'text_delta':
        ensureTurn(ev.timestamp).text += (p.text || '');
        break;
      case 'tool_call': {
        const t = ensureTurn(ev.timestamp);
        t.tools.push({
          id: p.tool_call_id || `tc_${t.tools.length}`,
          name: p.tool_name || 'tool',
          status: p.tool_status || 'running',
          args: p.tool_args,
          result: mergeToolResult(null, p.tool_result),
        });
        break;
      }
      case 'tool_call_update': {
        const t = ensureTurn(ev.timestamp);
        const found = t.tools.find((x) => x.id === p.tool_call_id);
        if (found) {
          if (p.tool_status) found.status = p.tool_status;
          if (p.tool_result) found.result = mergeToolResult(found.result, p.tool_result);
        }
        break;
      }
      case 'permission_requested': {
        const t = ensureTurn(ev.timestamp);
        t.permissions.push({
          requestId: p.request_id,
          toolName: p.tool_name || 'tool',
          title: p.title || '',
          args: p.args,
          resolved: false,
          allowed: null,
        });
        break;
      }
      case 'permission_resolved': {
        const t = ensureTurn(ev.timestamp);
        const reqId = p.permission && p.permission.request_id;
        const perm = t.permissions.find((x) => x.requestId === reqId);
        if (perm) {
          perm.resolved = true;
          perm.allowed = Boolean(p.permission_allowed);
        }
        break;
      }
      case 'turn_completed':
      case 'assistant_message': {
        const t = ensureTurn(ev.timestamp);
        if (p.text) t.text = p.text;
        t.usage = p.usage || t.usage;
        t.durationMs = p.duration_ms;
        t.toolCallsCount = p.tool_calls_count ?? t.tools.length;
        t.completed = true;
        curTurn = null;
        break;
      }
      case 'turn_cancelled': {
        const t = ensureTurn(ev.timestamp);
        t.usage = p.usage || t.usage;
        t.durationMs = p.duration_ms;
        t.toolCallsCount = p.tool_calls_count ?? t.tools.length;
        t.cancelled = true;
        t.completed = true;
        t.permissions = t.permissions.filter(pm => pm.resolved);
        for (const tool of t.tools) {
          if (['running', 'in_progress'].includes(tool.status)) tool.status = 'cancelled';
        }
        curTurn = null;
        break;
      }
      case 'turn_failed': {
        const t = ensureTurn(ev.timestamp);
        t.usage = p.usage || t.usage;
        t.error = p.error || 'Ход отменён или завершился с ошибкой';
        t.completed = true;
        curTurn = null;
        break;
      }
      case 'model_switched':
        curTurn = null;
        blocks.push({
          kind: 'system',
          text: `Модель переключена на **${p.backend} / ${p.model}** (${p.effort || 'medium'})${p.backend_changed ? ' · активирован перенос контекста' : ''}`,
        });
        break;
      case 'autonomy_updated':
        curTurn = null;
        blocks.push({
          kind: 'system',
          text: `Режим доступа изменён на **${formatAutonomyBadge(p.autonomy)}**`,
        });
        break;
      case 'chat_promoted_to_team':
        curTurn = null;
        blocks.push({
          kind: 'promoted',
          runId: p.run_id,
          teamId: p.team_id,
          goal: p.goal,
        });
        break;
      case 'chat_spawned_run':
        blocks.push({
          kind: 'spawned_run',
          runId: p.run_id || '',
          teamId: p.team_id || '',
          teamName: p.team_name || '',
          goal: p.goal || '',
          cwd: p.cwd || '',
          status: p.status || 'running',
          timestamp: ev.timestamp,
        });
        break;
      case 'curator_run_update':
        blocks.push({
          kind: 'curator_update',
          runId: p.run_id || '',
          teamId: p.team_id || '',
          teamName: p.team_name || '',
          event: p.event || '',
          status: p.status || '',
          summary: p.summary || '',
          question: p.question || '',
          agentId: p.agent_id || '',
          requestId: p.request_id || '',
          toolName: p.tool_name || '',
          recommendedArtifacts: Array.isArray(p.recommended_artifacts) ? p.recommended_artifacts : [],
          timestamp: ev.timestamp,
        });
        break;
      case 'system_notice':
        blocks.push({
          kind: 'system',
          text: p.text || '',
        });
        break;
      default:
        break;
    }
  }
  liveTurn = curTurn;
  cursor = state.chatEvents.length;
  return blocks;
}

export function updateChatTurn(stream) {
  const batch = state.chatEvents.slice(cursor);
  if (!batch.length) return;
  const current = liveTurn && stream.querySelector('[data-turn="'+CSS.escape(liveTurn.turnKey)+'"]');
  buildChatBlocks(batch,liveTurn);
  if (!liveTurn) return;
  if (!current) {
    stream.querySelector('.empty-state')?.remove();
    stream.insertAdjacentHTML('beforeend',renderChatBlock(liveTurn,state.activeChat));
    return;
  }
  const body = current.querySelector(':scope > .md-body');
  if (batch.some(e=>e.type === 'text_delta')) {
    patch(body, fragment(`<div class="md-body">${renderMarkdown(liveTurn.text)}</div>`));
  }
  if (batch.some(e=>e.type !== 'text_delta')) {
    const old = current.querySelector('.actions');
    const content = old?.querySelector('.thinking-content');
    const pos = content?.scrollTop || 0;
    if (content && batch.every(e=>e.type === 'thought_delta')) {
      const followThought = content.scrollHeight-pos-content.clientHeight <= 12;
      content.append(batch.map(e=>parsePayload(e).text || '').join(''));
      content.previousElementSibling.textContent = 'Размышления ('+liveTurn.thought.length+' симв.)';
      if (followThought) content.scrollTop = content.scrollHeight;
      return;
    }
    old?.querySelectorAll('[data-disclosure]').forEach(rememberDisclosure);
    if (old) rememberDisclosure(old);
    old?.remove();
    current.querySelector('.msg-header').insertAdjacentHTML('afterend',actions(liveTurn));
    current.querySelector('.thinking-content')?.scrollTo(0,pos);
  }
}

export function renderChatQueue(queue = []) {
  if (!queue.length) return '';
  return `<ol class="chat-queue-tray" aria-label="Очередь сообщений">${queue.map((m, i) => `
    <li>
      <span class="queue-position">${i + 1}</span>
      <span class="queue-preview">${escapeHTML(m.text.slice(0, 256))}</span>
      <button type="button" data-action="promote-queued-msg" data-id="${escapeHTML(m.message_id)}"
        title="Прервать текущий ответ и отправить сейчас" aria-label="Отправить сообщение ${i + 1} сейчас">⚡</button>
      <button type="button" data-action="cancel-queued-msg" data-id="${escapeHTML(m.message_id)}"
        title="Убрать из очереди" aria-label="Убрать сообщение ${i + 1} из очереди">×</button>
    </li>`).join('')}</ol>`;
}

function renderActiveChatView() {
  document.querySelectorAll('[data-disclosure]').forEach(rememberDisclosure);
  const c = state.activeChat;
  const models = getAllAvailableModels();
  const backends = Array.from(new Set([c.backend, 'agy', 'codex', ...models.map((m) => m.backend)].filter(Boolean)));
  const blocks = buildChatBlocks(state.chatEvents);
  const checkbox = document.getElementById('chat-msg-interrupt');
  const interrupt = checkbox?.checked && checkbox.dataset.turn === c.active_message_id;

  const streamHTML = blocks.length === 0
    ? `<div class="empty-state">Напишите сообщение ниже, чтобы начать работу в <code>${escapeHTML(c.cwd)}</code>.</div>`
    : blocks.map((b) => renderChatBlock(b, c)).join('');

  const skillsBadges = (c.skills || []).map((s) => `<span class="badge">${escapeHTML(s)}</span>`).join(' ');
  const curChatAutonomy = normalizeAutonomyUI(c.autonomy || getSystemDefaultAutonomy());

  return `
    <div class="chat-header">
      <div class="chat-header-info">
        <h2 class="chat-title">${escapeHTML(c.title || 'Новый чат')}</h2>
        <div class="chat-meta">
          <span class="badge ${isFullAccess(curChatAutonomy) ? 'badge-full-access' : ''}" title="Текущий режим доступа">${escapeHTML(formatAutonomyBadge(curChatAutonomy))}</span>
          ${c.persona_id ? `<span class="badge badge-running">@${escapeHTML(c.persona_id)}</span>` : ''}
          ${skillsBadges}
        </div>
        ${workspacePaths(c)}
      </div>

      <div class="chat-controls">
        <button class="btn btn-sm" data-action="edit-context">Контекст</button>
        <button class="btn btn-sm" data-action="metrics" aria-pressed="${document.body.classList.contains('metrics')}">Σ Метрики</button>
        <button type="button" class="btn btn-sm btn-purple" data-action="open-promote-modal">Передать команде ↗</button>
      </div>
    </div>

    <div class="turn-metrics chat-total">${chatUsage(state.chatEvents)}</div>
    <div id="chat-stream" class="chat-stream">
      ${streamHTML}
    </div>

    <form id="form-send-chat" class="composer-bar">
      <div id="chat-queue" aria-live="polite">${renderChatQueue(c.queued_messages)}</div>
      <div class="composer-inner">
        <textarea id="chat-input" data-chat="${escapeHTML(c.id)}" rows="2" placeholder="Написать ${escapeHTML(c.model)} (Enter — отправить, Shift+Enter — новая строка)…"></textarea>
        ${picker(`id="live-chat-autonomy" class="select-sm" title="Сменить режим доступа в живой сессии"`, `${options(Object.keys(accessNames), accessNames, curChatAutonomy)}`, `Сменить режим доступа в живой сессии`)}
        ${picker(`id="live-chat-backend" class="select-sm" title="Провайдер"`, `${options(backends, providerNames, c.backend)}`, `Провайдер`)}
        ${picker(`id="live-chat-model" class="select-sm" title="Модель выбранного провайдера"`, `${renderBackendModelOptionsHTML(c.backend, c.model)}`, `Модель выбранного провайдера`)}
        ${picker(`id="live-chat-effort" class="select-sm" title="Уровень усилия (effort)"`, `${options(Object.keys(effortNames),effortNames,c.effort || 'medium')}`, `Уровень усилия (effort)`)}

        <div class="chat-send-controls">
          ${state.chatGenerating ? `
            <label class="interrupt-label" title="Прервать текущий ответ при отправке">
              <input type="checkbox" id="chat-msg-interrupt" data-turn="${escapeHTML(c.active_message_id || '')}" ${interrupt ? 'checked' : ''}>Прервать
            </label>
            <button type="button" class="btn btn-sm btn-danger" data-action="stop-chat" data-id="${escapeHTML(c.active_message_id || '')}" title="Остановить текущий ответ">Стоп</button>` : ''}
          <button type="submit" class="btn btn-primary btn-sm">Отправить</button>
        </div>
      </div>
    </form>
  `;
}

export function renderSpawnedRunCard(b) {
  const liveRun = state.runs.find((r) => r.id === b.runId);
  const status = liveRun?.status || b.status || 'running';
  const teamTitle = liveRun?.team_name || b.teamName || b.teamId || 'Команда';
  const goalText = liveRun?.goal || b.goal || '';
  const m = liveRun?.metrics;
  const stats = [];
  if (m) {
    if (m.total_turns != null) stats.push(`${Number(m.total_turns)} ходов`);
    if (m.total_tool_calls != null) stats.push(`${Number(m.total_tool_calls)} вызовов`);
    if (m.wall_time_ms) stats.push(formatDuration(m.wall_time_ms));
  }
  const tone = status === 'completed' ? 'is-completed'
    : (status === 'failed' || status === 'stopped') ? 'is-failed'
    : (status.startsWith('waiting') || status.startsWith('paused')) ? 'is-attention'
    : 'is-active';
  return `
    <div class="msg-card curator-run-card ${tone}" data-spawned-run="${escapeHTML(b.runId)}">
      <div class="mini-sheet" data-action="jump-run" data-id="${escapeHTML(b.runId)}">${teamSheet(state.catalog.teams.find(t=>t.id===(liveRun?.team_id || b.teamId)),liveRun || {id:b.runId,status},state.traffic.get(b.runId),null,true)}</div>
      <div class="curator-run-body">
        <div class="curator-run-top">
          <div class="curator-run-head">
            ${indicator(status)}
            <strong class="curator-run-team" title="${escapeHTML(teamTitle)}">${escapeHTML(teamTitle)}</strong>
            <span class="curator-run-status">${escapeHTML(statusLabel(status))}</span>
          </div>
        </div>
        ${goalText ? `<div class="curator-run-goal">${escapeHTML(goalText)}</div>` : ''}
        <div class="curator-run-meta">
          <code title="${escapeHTML(b.runId)}">${liveRun?sessionCode("runs",liveRun.id):escapeHTML(b.teamId)}</code>
          ${stats.map((s) => `<span>${escapeHTML(s)}</span>`).join('')}
          <button type="button" class="btn btn-sm curator-jump-btn" data-action="jump-run" data-id="${escapeHTML(b.runId)}">Открыть запуск →</button>
        </div>
      </div>
    </div>
  `;
}

function renderChatBlock(b, chat) {
  const date = new Date(b.timestamp);
  const time = isNaN(date) ? '' : `<time>${date.toTimeString().slice(0,5)}</time>`;
  if (b.kind === 'user') {
    return `
      <div class="msg-card msg-user">
        <div class="msg-header"><span class="msg-author">${time} Вы</span></div>
        <div class="md-body">${renderMarkdown(b.text)}</div>
      </div>
    `;
  }
  if (b.kind === 'system') {
    return `<div class="msg-card msg-system"><div class="md-body">${renderMarkdown(b.text)}</div></div>`;
  }
  if (b.kind === 'spawned_run' || b.kind === 'promoted') {
    return renderSpawnedRunCard(b);
  }
  if (b.kind === 'curator_update') {
    const titles = {
      run_completed: 'Команда завершила работу',
      run_failed: 'Запуск завершился с ошибкой',
      run_stopped: 'Запуск остановлен',
      agent_asked_user: 'Команда ждёт ответа',
      run_waiting_user: 'Команда ждёт ответа',
      permission_requested: 'Запрос разрешения в команде',
      run_paused_quota: 'Запуск приостановлен по лимиту квоты',
    };
    const headline = Object.hasOwn(titles, b.event) ? titles[b.event] : 'Обновление запуска команды';
    const effectiveStatus = b.status || (
      b.event === 'run_completed' ? 'completed'
        : b.event === 'run_failed' ? 'failed'
        : b.event === 'run_stopped' ? 'stopped'
        : b.event === 'permission_requested' ? 'waiting_approval'
        : b.event === 'run_paused_quota' ? 'paused_quota'
        : 'waiting_user'
    );
    const teamTitle = b.teamName || b.teamId || '';
    const actorPrefix = b.agentId ? `@${b.agentId}` : '';
    let detail = '';
    if (b.event === 'permission_requested') {
      const toolPart = b.toolName ? toolLabel(b.toolName) : '';
      detail = [actorPrefix, toolPart, b.summary].filter(Boolean).join(' · ');
    } else if (b.question) {
      detail = actorPrefix ? `${actorPrefix}: ${b.question}` : b.question;
    } else if (b.summary) {
      detail = actorPrefix ? `${actorPrefix}: ${b.summary}` : b.summary;
    }
    const tone = effectiveStatus === 'completed' ? 'is-completed'
      : (effectiveStatus === 'failed' || effectiveStatus === 'stopped') ? 'is-failed'
      : 'is-attention';
    return `
      <div class="msg-card curator-update-row ${tone}" data-curator-update="${escapeHTML(b.runId)}">
        <div class="curator-update-main">
          ${indicator(effectiveStatus)}
          <div class="curator-update-copy">
            <div class="curator-update-title">
              <strong>${escapeHTML(headline)}</strong>
              ${teamTitle ? `<span class="curator-update-team" title="${escapeHTML(teamTitle)}">· ${escapeHTML(teamTitle)}</span>` : ''}
            </div>
            ${detail ? `<div class="curator-update-detail">${renderMarkdown(detail)}</div>` : ''}
            ${b.recommendedArtifacts.map(name=>`<button class="artifact-chip" data-action="chat-artifact" data-id="${escapeHTML(b.runId)}" data-name="${escapeHTML(name)}">§ ${escapeHTML(name)}</button>`).join('')}
          </div>
        </div>
        ${b.runId ? `<button type="button" class="btn btn-sm curator-jump-btn" data-action="jump-run" data-id="${escapeHTML(b.runId)}">Открыть запуск →</button>` : ''}
      </div>
    `;
  }

  const permsHTML = b.permissions.map((pm) => renderPermissionCard('chat', chat.id, '', pm)).join('');

  const errHTML = b.error ? `<div class="validation-box validation-err" style="margin-top:8px;">${escapeHTML(b.error)}</div>` : '';

  let metricsHTML = '';
  if (b.completed || b.usage) {
    const u = b.usage || {};
    const parts = [];
    if (b.usage) parts.push(tokenSummary(u));
    if (b.toolCallsCount || b.tools.length) parts.push(`вызовы: ${b.toolCallsCount || b.tools.length}`);
    if (b.durationMs != null) parts.push(`${b.durationMs} мс`);
    if (parts.length > 0) {
      metricsHTML = `<div class="turn-metrics">${parts.map((p) => `<span>${escapeHTML(p)}</span>`).join('')}</div>`;
    }
  }

  return `
    <div class="msg-card" data-turn="${escapeHTML(b.turnKey)}">
      <div class="msg-header">
        <span class="msg-author">${time} ${escapeHTML(chat.persona_id || "Ассистент")} <span class="badge">${escapeHTML(chat.backend)} · ${escapeHTML(chat.model)}</span></span>
        ${!b.completed ? `<span class="badge badge-thinking">генерация…</span>` : ''}
      </div>
      ${actions(b)}
      ${permsHTML}
      <div class="md-body">${renderMarkdown(b.text)}</div>
      ${b.cancelled ? '<span class="chat-cancelled">Ответ остановлен пользователем</span>' : ''}
      ${errHTML}
      ${metricsHTML}
    </div>
  `;
}

function renderPermissionCard(scope, targetId, agentId, pm) {
  const argsText = pm.args ? (typeof pm.args === 'string' ? pm.args : JSON.stringify(pm.args, null, 2)) : '';
  if (pm.resolved) {
    return `
      <div class="perm-card perm-card-resolved">
        <div style="display:flex;justify-content:space-between;align-items:center;">
          <span>Запрос на <code>${escapeHTML(toolLabel(pm.toolName))}</code></span>
          <span class="badge ${pm.allowed ? 'badge-completed' : 'badge-failed'}">${pm.allowed ? 'Разрешено' : 'Отклонено'}</span>
        </div>
      </div>
    `;
  }
  return `
    <div class="perm-card">
      <div class="perm-title">${icon("shield")} Запрос разрешения · ${escapeHTML(toolLabel(pm.toolName))}${agentId ? ` (@${escapeHTML(agentId)})` : ''}</div>
      ${pm.title ? `<div style="font-size:12.5px;margin-bottom:6px;">${escapeHTML(pm.title)}</div>` : ''}
      ${argsText ? `<pre style="margin:6px 0;padding:8px;background:var(--bg-root);border-radius:6px;font-size:11.5px;overflow-x:auto;">${escapeHTML(argsText)}</pre>` : ''}
      <div class="perm-actions">
        <button type="button" class="btn btn-sm btn-success" data-action="resolve-perm" data-scope="${scope}" data-target="${escapeHTML(targetId)}" data-agent="${escapeHTML(agentId)}" data-req="${escapeHTML(pm.requestId)}" data-allow="1">Разрешить</button>
        <button type="button" class="btn btn-sm btn-full-access" data-action="resolve-perm-full-access" data-scope="${scope}" data-target="${escapeHTML(targetId)}" data-agent="${escapeHTML(agentId)}" data-req="${escapeHTML(pm.requestId)}" title="Одобрить запрос и включить полный доступ без повторных подтверждений">Полный доступ</button>
        <button type="button" class="btn btn-sm btn-danger" data-action="resolve-perm" data-scope="${scope}" data-target="${escapeHTML(targetId)}" data-agent="${escapeHTML(agentId)}" data-req="${escapeHTML(pm.requestId)}" data-allow="0">Отклонить</button>
      </div>
    </div>
  `;
}


export { renderCreateChatForm, renderActiveChatView, renderPermissionCard };

export function actions(b) {
  const count=b.tools.length+Number(!!b.thought);
  if (!count) return '';
  const thinkingHTML = b.thought ? `
    <details class="thinking-block" ${disclosure(b,'thought',!b.completed)}>
      <summary>Размышления (${b.thought.length} симв.)</summary>
      <div class="thinking-content">${escapeHTML(b.thought)}</div>
    </details>
  ` : '';

  const toolsHTML = b.tools.length > 0 ? `
    <div class="tool-pills">
      ${b.tools.map((tc) => `
        <div class="tool-pill tool-item">
          <span class="tool-pill-name">${icon('code')} ${escapeHTML(toolLabel(tc.name))}</span>
          <span class="tool-pill-meta">${escapeHTML(statusLabel(tc.status))}</span>
          ${tc.args ? `<details ${disclosure(b,'tool:'+tc.id+':args',false)}>
            <summary>${typeof tc.args === 'string' ? 'Команда' : 'Параметры'}</summary>
            <pre>${escapeHTML(typeof tc.args === 'string' ? tc.args : JSON.stringify(tc.args, null, 2))}</pre>
          </details>` : ''}
          ${hasToolResult(tc) ? `<details ${disclosure(b,'tool:'+tc.id+':out',false)}>
            <summary>Вывод ${toolExitBadge(tc)}</summary>
            ${renderToolResult(tc)}
          </details>` : ''}
        </div>
      `).join('')}
    </div>
  ` : '';

  const active=!b.completed && b.tools.findLast(t=>['running','in_progress'].includes(t.status));
  return `<details class="actions" ${disclosure(b,'actions',!b.turnKey && !b.completed)}><summary>${!b.completed && b.thought ? "Рассуждает… · " : ""}Действия · ${count} ${active?' · '+escapeHTML(toolLabel(active.name)):''}</summary>${thinkingHTML}${toolsHTML}</details>`;
}

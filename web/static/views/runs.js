import {fragment, patch} from './patch.js';
import { icon } from '../icons.js';
import { escapeHTML, renderMarkdown } from '../markdown.js';
import { state, formatAutonomyBadge, toolLabel, statusLabel, parsePayload, isTerminalRunStatus } from '../api.js';
import { actions, renderPermissionCard } from './chat.js';
import { mergeToolResult } from './tool_output.js';
function time(ev) {
  const date = new Date(ev.timestamp);
  return isNaN(date) ? '' : `<time>${date.toTimeString().slice(0,5)}</time>`;
}

function artifactLabel(name) {
  const rev=state.runArtifacts.find(a=>a.name===name)?.revision;
  return '§ '+escapeHTML(name)+(rev?' · rev '+Number(rev):'');
}

function transfer(from, to, text, ev, urgent) {
  const sender = from === 'user' ? 'Вы' : '@'+escapeHTML(from);
  const target = to === 'user' ? 'Вы' : '@'+escapeHTML(to);
  const monogram = from === 'user' ? 'Вы' : Array.from(from || 'system')[0]?.toUpperCase();
  const refs = parsePayload(ev).artifact_refs;
  return `<div class="feed-event transfer ${from === 'user' ? 'mine' : ''}">
    <span class="monogram" aria-hidden="true">${escapeHTML(monogram)}</span>
    <div class="feed-route">
      <span><strong>${sender}</strong> ${urgent ? icon('bolt') : ''} → <strong>${target}</strong></span>
      ${time(ev)}
    </div>
    <div class="md-body">${renderMarkdown(text)}</div>
    ${Array.isArray(refs) && refs.length ? `
      <div class="artifact-ref-chips">
        ${refs.map(name => `<button type="button" class="artifact-chip" data-action="select-artifact" data-name="${escapeHTML(name)}">${artifactLabel(name)}</button>`).join('')}
      </div>` : ''}
  </div>`;
}

// Cards are ordered by journal sequence. Ignore unchanged history and only
// parse HTML for new or updated cards (including late permission responses).
const rendered = new WeakMap();
function paintCards(feed, cards) {
  if (cards.length && feed.classList.contains('pending-run')) {
    cards.unshift({seq:0,html:`<div class="pending-title">Открытые запросы · ${cards.length}</div>`});
  }
  if (feed.id === 'run-feed-stream') {
    if (state.runHasMore || feed.dataset.earlier === 'true') {
      cards.unshift({seq:-1,html:'<button class="btn btn-sm history-page" data-action="load-earlier-run-events">↑ Загрузить ранние события</button>'});
    }
    if (feed.dataset.newer === 'true') {
      cards.push({seq:Infinity,html:'<button class="btn btn-sm history-page" data-action="load-newer-run-events">Загрузить следующие события ↓</button>'});
    }
  }
  let node = feed.firstElementChild;
  for (const {seq,html} of cards) {
    while (node && rendered.get(node).seq < seq) {
      const next = node.nextElementSibling;
      node.remove();
      node = next;
    }
    if (!node || rendered.get(node).seq !== seq) {
      const added = fragment(html);
      feed.insertBefore(added,node);
      rendered.set(added,{seq,html});
    } else {
      if (rendered.get(node).html !== html) {
        patch(node,fragment(html));
        rendered.set(node,{seq,html});
      }
      node = node.nextElementSibling;
    }
  }
  while (node) {
    const next = node.nextElementSibling;
    node.remove();
    node = next;
  }
}

// A resolution can be outside both the mounted window and loaded pages.
function permissionCard(run,id,pm) {
  if (!pm.resolved && pm.seq <= state.runPendingSeq &&
      !state.runPendingPermissions.some(p=>p.request_id === pm.requestId)) {
    return '<div class="perm-card perm-card-resolved">Запрос закрыт</div>';
  }
  return renderPermissionCard('run',run.id,id,pm);
}

function renderRunFeed(feed, run, events, filterAgent) {
  // Track resolved permissions and answered user questions
  const resolvedPerms = new Map();
  const answeredAgentsAfterSeq = new Map();
  for (const ev of events) {
    const p = parsePayload(ev);
    if (ev.type === 'permission_resolved' && p.permission && p.permission.request_id) {
      resolvedPerms.set(p.permission.request_id, Boolean(p.permission_allowed));
    }
    if (ev.type === 'user_message') {
      const target = p.to || ev.agent_id;
      answeredAgentsAfterSeq.set(target, ev.seq);
    }
  }

  if (filterAgent !== 'all') {
    return renderAgentInternalLog(feed, run, events, filterAgent, resolvedPerms);
  }

  // A direct reply has no delegation since turn start, and no delegation
  // or final report before the next user message / turn. Scan each way once.
  const directReplyTurnSeqs = new Set();
  const delegated = new Set();
  const sender = ev => parsePayload(ev).from || ev.agent_id;
  for (const ev of events) {
    if (ev.type === 'run_continued') delegated.clear();
    if (ev.type === 'turn_started') delegated.delete(ev.agent_id);
    if (ev.type === 'message_queued') delegated.add(sender(ev));
    if (ev.type === 'turn_completed' && ev.agent_id && !delegated.has(ev.agent_id) &&
        String(parsePayload(ev).text || '').trim()) directReplyTurnSeqs.add(ev.seq);
  }
  delegated.clear();
  let report = -1;
  const nextTurn = new Map();
  for (let i = events.length - 1; i >= 0; i--) {
    const ev = events[i];
    if (ev.type === 'run_continued' || ev.type === 'user_message') {
      delegated.clear();
      report = -1;
    }
    if (ev.type === 'turn_started') {
      delegated.delete(ev.agent_id);
      nextTurn.set(ev.agent_id,i);
    }
    if (ev.type === 'message_queued') delegated.add(sender(ev));
    if (['run_completed','run_failed','run_stopped'].includes(ev.type)) report = i;
    if (delegated.has(ev.agent_id) || (report >= 0 && report < (nextTurn.get(ev.agent_id) ?? Infinity))) {
      directReplyTurnSeqs.delete(ev.seq);
    }
  }

  const cards = [];
  const add = (ev,html) => cards.push({seq:ev.seq,html});
  let completedReportIdx = 0;
  const totalCompletedReports = events.filter((e) => e.type === 'run_completed').length;

  for (const ev of events) {
    const p = parsePayload(ev);
    switch (ev.type) {
      case 'member_added':
      case 'member_removed': {
        const joined = ev.type === 'member_added';
        const source = p.parent_role ? 'от @'+p.parent_role : p.origin === 'user' ? 'пользователем' : '';
        const detail = joined ? source : p.reason === 'removed_by_user' ? 'по решению пользователя' : p.reason;
        add(ev,`<div class="feed-event member-event">
          <strong>@${escapeHTML(p.agent_id || ev.agent_id)}</strong>
          ${joined ? 'добавлен' : 'завершил работу'} ${escapeHTML(detail || '')} ${time(ev)}</div>`);
        break;
      }
      case 'run_continued': {
        const tgt = p.target_agent_id ? ` → @${escapeHTML(p.target_agent_id)}` : '';
        add(ev,`
          <div class="feed-round-divider">
            <span>↻ Продолжение${tgt}</span>
          </div>
        `);
        break;
      }
      case 'user_message':
        add(ev,transfer('user', p.to || ev.agent_id || run.entry_agent_id, p.text, ev, p.interrupt));
        break;
      case 'message_queued': {
        if (p.from === 'user') break;
        add(ev,transfer(p.from || ev.agent_id || 'system', p.to, p.summary || '', ev, p.priority === 'high'));
        break;
      }
      case 'turn_completed': {
        if (directReplyTurnSeqs.has(ev.seq)) {
          add(ev,transfer(ev.agent_id, 'user', p.text, ev, false));
        }
        break;
      }
      case 'artifact_updated':
        add(ev,`
          <div class="feed-event" style="display:flex;align-items:center;justify-content:space-between;gap:10px;">
            <div>
              <strong>@${escapeHTML(ev.agent_id || p.author || 'system')}</strong> обновил артефакт
              <button type="button" class="artifact-chip" data-action="select-artifact" data-name="${escapeHTML(p.name || '')}">§ ${escapeHTML(p.name || '')} · rev ${Number(p.revision || 1)}</button>
              <div style="font-size:12px;color:var(--text-muted);margin-top:3px;">${escapeHTML(p.summary || '')}</div>
            </div>
          </div>
        `);
        break;
      case 'permission_requested': {
        const reqId = p.request_id;
        const pm = {
          seq: ev.seq, requestId: reqId,
          toolName: p.tool_name || 'tool',
          title: p.title || '',
          args: p.args,
          resolved: resolvedPerms.has(reqId),
          allowed: resolvedPerms.get(reqId),
        };
        add(ev,permissionCard(run,ev.agent_id,pm));
        break;
      }
      case 'agent_asked_user': {
        const hasAnswer = (answeredAgentsAfterSeq.get(ev.agent_id) || 0) > ev.seq;
        const closed = hasAnswer || Boolean(p.unattended) ||
          (ev.seq <= state.runPendingSeq && !state.runPendingQuestions.some(q=>q.seq === ev.seq));
        const label = hasAnswer ? 'Ответ получен' : p.unattended ? 'Автономный режим' : closed ? 'Вопрос закрыт' : 'Вопрос к вам';
        add(ev,`
          <div class="feed-event feed-event-question">
            <div class="feed-route">
              <strong>${icon('question')} @${escapeHTML(ev.agent_id)} · ${label}</strong>
              ${time(ev)}
            </div>
            <div class="md-body">${renderMarkdown(p.question || '')}</div>
            ${!closed && !isTerminalRunStatus(run.status) ? `
              <div class="ask-reply">
                <input type="text" class="ask-reply-input" data-seq="${Number(ev.seq)}" data-agent="${escapeHTML(ev.agent_id)}" placeholder="Ваш ответ для @${escapeHTML(ev.agent_id)}…">
                <button type="button" class="btn btn-sm" data-action="reply-ask-user" data-agent="${escapeHTML(ev.agent_id)}">Ответить</button>
              </div>
            ` : ''}
          </div>
        `);
        break;
      }
      case 'run_waiting_user':
        add(ev,`
          <div class="feed-event feed-event-ready">
            ✓ Команда ответила и готова к следующему вопросу или новой задаче (сессии гибернированы, память и артефакты сохранены).
          </div>
        `);
        break;
      case 'run_wrapping_up':
        add(ev,`
          <div class="feed-event" style="border-color:rgba(245,158,11,0.45);">
            <strong>Фаза защищённого завершения</strong> (${escapeHTML(p.reason || '')}) — второстепенные роли остановлены, финальный отчёт передан <code>@${escapeHTML(run.entry_agent_id)}</code>.
          </div>
        `);
        break;
      case 'autonomy_updated':
        add(ev,`
          <div class="feed-event msg-system">
            Режим доступа изменён на <strong>${escapeHTML(formatAutonomyBadge(p.autonomy))}</strong>${p.agent_id ? ` для <code>@${escapeHTML(p.agent_id)}</code>` : ' для всей команды'}.
          </div>
        `);
        break;
      case 'run_completed':
      case 'run_failed':
      case 'run_stopped': {
        let reportTitle = 'Итоговый отчёт';
        if (ev.type === 'run_completed') {
          completedReportIdx += 1;
          if (totalCompletedReports > 1) {
            reportTitle = `Итоговый отчёт #${completedReportIdx}`;
          }
        } else if (ev.type === 'run_failed') {
          reportTitle = 'Ошибка запуска';
        } else if (ev.type === 'run_stopped') {
          reportTitle = 'Запуск остановлен';
        }
        const recs = Array.isArray(p.recommended_artifacts) ? p.recommended_artifacts : [];
        const summaryText = (p.summary != null && String(p.summary) !== '') ? p.summary : (run.final_summary || '');
        add(ev,`
          <div class="feed-event ${ev.type === 'run_completed' ? 'feed-event-complete' : 'failed'}">
            <div class="feed-route">
              <strong>${icon(ev.type === 'run_completed' ? 'check' : 'close')} ${escapeHTML(reportTitle)}</strong>
              ${time(ev)}
            </div>
            <div class="md-body">${renderMarkdown(summaryText)}</div>
            ${recs.length > 0 ? `
              <div class="artifact-ref-chips">
                ${recs.map((name) => `<button type="button" class="artifact-chip" data-action="select-artifact" data-name="${escapeHTML(name)}">${artifactLabel(name)}</button>`).join('')}
              </div>
            ` : ''}
          </div>
        `);
        break;
      }
      default:
        break;
    }
  }

  if (!cards.length && !feed.classList.contains('pending-run')) cards.push({seq:0,html:'<div class="empty-state">Ожидание активности команды…</div>'});
  paintCards(feed,cards);
}

function renderAgentInternalLog(feed, run, events, agentId, resolvedPerms) {
  const blocks = [];
  let cur = null;

  let seq;
  const tools = new Map();
  const ensureTurn = () => {
    if (!cur) {
      tools.clear();
      cur = { turnKey: run.id+':'+agentId+':'+seq, thought: '', text: '', tools: [], perms: [], completed: false, error: '' };
      blocks.push({seq, kind: 'turn', data: cur });
    }
    return cur;
  };

  for (const ev of events) {
    const p = parsePayload(ev);
    seq = ev.seq;
    if (ev.type === 'run_continued') {
      cur = null;
      blocks.push({seq, kind: 'continued', target: p.target_agent_id || '' });
      continue;
    }
    if (ev.type === 'user_message' && (p.to || ev.agent_id) === agentId) {
      cur = null;
      blocks.push({seq, kind:'msg',from:'user',to:agentId,summary:p.text,ev,urgent:p.interrupt});
      continue;
    }
    if (ev.type === 'message_queued' && p.from !== 'user' && (p.to === agentId || (p.from || ev.agent_id) === agentId)) {
      cur = null;
      blocks.push({seq,
        kind: 'msg', ev, urgent: p.priority === 'high',
        from: p.from || ev.agent_id,
        to: p.to,
        summary: p.summary || '',
      });
      continue;
    }
    if (ev.agent_id !== agentId) continue;

    switch (ev.type) {
      case 'turn_started':
        cur = null;
        ensureTurn();
        break;
      case 'thought_delta':
        ensureTurn().thought += (p.text || '');
        break;
      case 'text_delta':
        ensureTurn().text += (p.text || '');
        break;
      case 'tool_call': {
        const t = ensureTurn();
        const tool = {
          id: p.tool_call_id || `tc_${t.tools.length}`,
          name: p.tool_name || 'tool',
          status: p.tool_status || 'running',
          args: p.tool_args,
          result: mergeToolResult(null, p.tool_result),
        };
        t.tools.push(tool);
        tools.set(tool.id,tool);
        break;
      }
      case 'tool_call_update': {
        ensureTurn();
        const f = tools.get(p.tool_call_id);
        if (f) {
          if (p.tool_status) f.status = p.tool_status;
          if (p.tool_result) f.result = mergeToolResult(f.result, p.tool_result);
        }
        break;
      }
      case 'permission_requested': {
        const t = ensureTurn();
        t.perms.push({
          seq: ev.seq, requestId: p.request_id,
          toolName: p.tool_name || 'tool',
          title: p.title || '',
          args: p.args,
          resolved: resolvedPerms.has(p.request_id),
          allowed: resolvedPerms.get(p.request_id),
        });
        break;
      }
      case 'turn_completed': {
        const t = ensureTurn();
        if (p.text) t.text = p.text;
        t.completed = true;
        cur = null;
        break;
      }
      case 'turn_cancelled_or_failed': {
        const t = ensureTurn();
        t.error = p.error || 'Ход отменён';
        t.completed = true;
        cur = null;
        break;
      }
      case 'session_reset':
        cur = null;
        blocks.push({seq, kind: 'reset', reason: p.reason || 'session_scope' });
        break;
      default:
        break;
    }
  }

  if (blocks.length === 0) {
    return paintCards(feed,[{seq:0,html:`<div class="empty-state">У роли <code>@${escapeHTML(agentId)}</code> пока нет записанных ходов.</div>`}]);
  }

  function card(b) {
    if (b.kind === 'continued') {
      const tgt = b.target ? ` → @${escapeHTML(b.target)}` : '';
      return `<div class="feed-round-divider"><span>↻ Продолжение${tgt}</span></div>`;
    }
    if (b.kind === 'msg') return transfer(b.from, b.to, b.summary, b.ev, b.urgent);
    if (b.kind === 'reset') {
      return `<div class="msg-card msg-system">Контекст сессии сброшен (<code>${escapeHTML(b.reason)}</code>) — без накопления лишних токенов.</div>`;
    }
    const d = b.data;
    return `
      <div class="feed-event">
        <div class="feed-route">
          <strong>${d.error ? 'Ошибка хода' : d.completed ? 'Ход завершён' : 'Текущий ход'}</strong>
          ${icon(d.error ? 'close' : d.completed ? 'check' : 'code')}
        </div>
        ${actions(d)}
        ${d.perms.map((pm) => permissionCard(run,agentId,pm)).join('')}
        ${d.text ? `<div class="md-body">${renderMarkdown(d.text)}</div>` : ''}
        ${d.error ? `<div class="validation-box validation-err">${escapeHTML(d.error)}</div>` : ''}
      </div>
    `;
  }
  paintCards(feed,blocks.map(b=>({seq:b.seq,html:card(b)})));
}

export { renderRunFeed };

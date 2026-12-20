import { icon } from '../icons.js';
import { escapeHTML, renderMarkdown } from '../markdown.js';
import { formatAutonomyBadge, toolLabel, statusLabel, parsePayload, isTerminalRunStatus } from '../api.js';
import { renderPermissionCard } from './chat.js';
function time(ev) {
  const date = new Date(ev.timestamp);
  return isNaN(date) ? '' : `<time>${date.toTimeString().slice(0,5)}</time>`;
}

function transfer(from, to, text, ev, urgent) {
  const sender = from === 'user' ? 'Вы' : '@'+escapeHTML(from);
  const target = to === 'user' ? 'Вы' : '@'+escapeHTML(to);
  const monogram = from === 'user' ? 'Вы' : Array.from(from || 'system')[0]?.toUpperCase();
  const refs = parsePayload(ev.payload).artifact_refs;
  return `<div class="feed-event transfer ${from === 'user' ? 'mine' : ''}">
    <span class="monogram" aria-hidden="true">${escapeHTML(monogram)}</span>
    <div class="feed-route">
      <span><strong>${sender}</strong> ${urgent ? icon('bolt') : ''} → <strong>${target}</strong></span>
      ${time(ev)}
    </div>
    <div class="md-body">${renderMarkdown(text)}</div>
    ${Array.isArray(refs) && refs.length ? `
      <div class="artifact-ref-chips">
        ${refs.map(name => `<button type="button" class="artifact-chip" data-action="select-artifact" data-name="${escapeHTML(name)}">${icon('files')} ${escapeHTML(name)}</button>`).join('')}
      </div>` : ''}
  </div>`;
}

function renderRunFeed(run, events, filterAgent) {
  // Track resolved permissions and answered user questions
  const resolvedPerms = new Map();
  const answeredAgentsAfterSeq = new Map();
  for (const ev of events) {
    const p = parsePayload(ev.payload);
    if (ev.type === 'permission_resolved' && p.permission && p.permission.request_id) {
      resolvedPerms.set(p.permission.request_id, Boolean(p.permission_allowed));
    }
    if (ev.type === 'user_message') {
      const target = p.to || ev.agent_id;
      answeredAgentsAfterSeq.set(target, ev.seq);
    }
  }

  if (filterAgent !== 'all') {
    return renderAgentInternalLog(run, events, filterAgent, resolvedPerms);
  }

  // Identify direct Q&A / text-only reply turns (turns that finished with text without calling team_send, on_turn_end, or team_complete_run)
  const directReplyTurnSeqs = new Set();
  for (let i = 0; i < events.length; i++) {
    const ev = events[i];
    if (ev.type !== 'turn_completed' || !ev.agent_id) continue;
    const p = parsePayload(ev.payload);
    if (!p.text || !String(p.text).trim()) continue;

    let delegatedOrCompleted = false;
    for (let j = i - 1; j >= 0; j--) {
      const prev = events[j];
      if (prev.type === 'turn_started' && prev.agent_id === ev.agent_id) break;
      if (prev.type === 'run_continued') break;
      if (prev.type === 'message_queued') {
        const mp = parsePayload(prev.payload);
        if ((mp.from || prev.agent_id) === ev.agent_id) {
          delegatedOrCompleted = true;
          break;
        }
      }
    }
    if (!delegatedOrCompleted) {
      for (let j = i + 1; j < events.length; j++) {
        const nxt = events[j];
        if (nxt.type === 'run_continued' || nxt.type === 'user_message') break;
        if (nxt.type === 'turn_started' && nxt.agent_id === ev.agent_id) break;
        if (nxt.type === 'run_completed' || nxt.type === 'run_failed' || nxt.type === 'run_stopped') {
          delegatedOrCompleted = true;
          break;
        }
        if (nxt.type === 'message_queued') {
          const mp = parsePayload(nxt.payload);
          if ((mp.from || nxt.agent_id) === ev.agent_id) {
            delegatedOrCompleted = true;
            break;
          }
        }
      }
    }
    if (!delegatedOrCompleted) {
      directReplyTurnSeqs.add(ev.seq);
    }
  }

  const cards = [];
  let completedReportIdx = 0;
  const totalCompletedReports = events.filter((e) => e.type === 'run_completed').length;

  for (const ev of events) {
    const p = parsePayload(ev.payload);
    switch (ev.type) {
      case 'run_continued': {
        const tgt = p.target_agent_id ? ` → @${escapeHTML(p.target_agent_id)}` : '';
        cards.push(`
          <div class="feed-round-divider">
            <span>↻ Продолжение${tgt}</span>
          </div>
        `);
        break;
      }
      case 'user_message':
        cards.push(transfer('user', p.to || ev.agent_id || run.entry_agent_id, p.text, ev, p.interrupt));
        break;
      case 'message_queued': {
        if (p.from === 'user') break;
        cards.push(transfer(p.from || ev.agent_id || 'system', p.to, p.summary || '', ev, p.priority === 'high'));
        break;
      }
      case 'turn_completed': {
        if (directReplyTurnSeqs.has(ev.seq)) {
          cards.push(transfer(ev.agent_id, 'user', p.text, ev, false));
        }
        break;
      }
      case 'artifact_updated':
        cards.push(`
          <div class="feed-event" style="display:flex;align-items:center;justify-content:space-between;gap:10px;">
            <div>
              <strong>@${escapeHTML(ev.agent_id || p.author || 'system')}</strong> обновил артефакт
              <button type="button" class="artifact-chip" data-action="select-artifact" data-name="${escapeHTML(p.name || '')}">${icon("files")} ${escapeHTML(p.name || '')} (рев. ${Number(p.revision || 1)})</button>
              <div style="font-size:12px;color:var(--text-muted);margin-top:3px;">${escapeHTML(p.summary || '')}</div>
            </div>
          </div>
        `);
        break;
      case 'permission_requested': {
        const reqId = p.request_id;
        const pm = {
          requestId: reqId,
          toolName: p.tool_name || 'tool',
          title: p.title || '',
          args: p.args,
          resolved: resolvedPerms.has(reqId),
          allowed: resolvedPerms.get(reqId),
        };
        cards.push(renderPermissionCard('run', run.id, ev.agent_id, pm));
        break;
      }
      case 'agent_asked_user': {
        const answered = (answeredAgentsAfterSeq.get(ev.agent_id) || 0) > ev.seq || Boolean(p.unattended);
        cards.push(`
          <div class="feed-event feed-event-question">
            <div class="feed-route">
              <strong>${icon('question')} @${escapeHTML(ev.agent_id)} · ${answered ? 'Ответ получен' : 'Вопрос к вам'}</strong>
              ${time(ev)}
            </div>
            <div class="md-body">${renderMarkdown(p.question || '')}</div>
            ${!answered && !isTerminalRunStatus(run.status) ? `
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
        cards.push(`
          <div class="feed-event feed-event-ready">
            ✓ Команда ответила и готова к следующему вопросу или новой задаче (сессии гибернированы, память и артефакты сохранены).
          </div>
        `);
        break;
      case 'run_wrapping_up':
        cards.push(`
          <div class="feed-event" style="border-color:rgba(245,158,11,0.45);">
            <strong>Фаза защищённого завершения</strong> (${escapeHTML(p.reason || '')}) — второстепенные роли остановлены, финальный отчёт передан <code>@${escapeHTML(run.entry_agent_id)}</code>.
          </div>
        `);
        break;
      case 'autonomy_updated':
        cards.push(`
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
        cards.push(`
          <div class="feed-event ${ev.type === 'run_completed' ? 'feed-event-complete' : 'failed'}">
            <div class="feed-route">
              <strong>${icon(ev.type === 'run_completed' ? 'check' : 'close')} ${escapeHTML(reportTitle)}</strong>
              ${time(ev)}
            </div>
            <div class="md-body">${renderMarkdown(summaryText)}</div>
            ${recs.length > 0 ? `
              <div class="artifact-ref-chips">
                ${recs.map((name) => `<button type="button" class="artifact-chip" data-action="select-artifact" data-name="${escapeHTML(name)}">${icon('file')} ${escapeHTML(name)}</button>`).join('')}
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

  return cards.length > 0
    ? cards.join('')
    : `<div class="empty-state">Ожидание активности команды…</div>`;
}

function renderAgentInternalLog(run, events, agentId, resolvedPerms) {
  const blocks = [];
  let cur = null;

  const ensureTurn = () => {
    if (!cur) {
      cur = { thought: '', text: '', tools: [], perms: [], completed: false, error: '' };
      blocks.push({ kind: 'turn', data: cur });
    }
    return cur;
  };

  for (const ev of events) {
    const p = parsePayload(ev.payload);
    if (ev.type === 'run_continued') {
      cur = null;
      blocks.push({ kind: 'continued', target: p.target_agent_id || '' });
      continue;
    }
    if (ev.type === 'user_message' && (p.to || ev.agent_id) === agentId) {
      cur = null;
      blocks.push({kind:'msg',from:'user',to:agentId,summary:p.text,ev,urgent:p.interrupt});
      continue;
    }
    if (ev.type === 'message_queued' && p.from !== 'user' && (p.to === agentId || (p.from || ev.agent_id) === agentId)) {
      cur = null;
      blocks.push({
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
        t.tools.push({
          id: p.tool_call_id || `tc_${t.tools.length}`,
          name: p.tool_name || 'tool',
          status: p.tool_status || 'running',
          args: p.tool_args,
        });
        break;
      }
      case 'tool_call_update': {
        const t = ensureTurn();
        const f = t.tools.find((x) => x.id === p.tool_call_id);
        if (f && p.tool_status) f.status = p.tool_status;
        break;
      }
      case 'permission_requested': {
        const t = ensureTurn();
        t.perms.push({
          requestId: p.request_id,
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
        blocks.push({ kind: 'reset', reason: p.reason || 'session_scope' });
        break;
      default:
        break;
    }
  }

  if (blocks.length === 0) {
    return `<div class="empty-state">У роли <code>@${escapeHTML(agentId)}</code> пока нет записанных ходов.</div>`;
  }

  return blocks.map((b) => {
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
        ${d.thought ? `
          <details class="thinking-block" ${!d.completed ? 'open' : ''}>
            <summary>Размышления (${d.thought.length} симв.)</summary>
            <div class="thinking-content">${escapeHTML(d.thought)}</div>
          </details>
        ` : ''}
        ${d.tools.length > 0 ? `
          <div class="tool-pills">
            ${d.tools.map((tc) => `
              <details class="tool-pill">
                <summary><span>${icon('code')} ${escapeHTML(toolLabel(tc.name))}</span><span>${escapeHTML(statusLabel(tc.status))}</span></summary>
                ${tc.args ? `<pre>${escapeHTML(typeof tc.args === 'string' ? tc.args : JSON.stringify(tc.args, null, 2))}</pre>` : ''}
              </details>
            `).join('')}
          </div>
        ` : ''}
        ${d.perms.map((pm) => renderPermissionCard('run', run.id, agentId, pm)).join('')}
        ${d.text ? `<div class="md-body">${renderMarkdown(d.text)}</div>` : ''}
        ${d.error ? `<div class="validation-box validation-err">${escapeHTML(d.error)}</div>` : ''}
      </div>
    `;
  }).join('');
}

export { renderRunFeed };

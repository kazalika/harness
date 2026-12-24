import { escapeHTML } from '../markdown.js';
import { parsePayload } from '../api.js';

const fields = ['fresh','cached','totalInput','thought','output','total'];
const fmt = n => Number(n || 0).toLocaleString('ru-RU');
const pct = (part,total) => total ? fmt(Math.round(1000*part/total)/10)+'%' : '—';

function normalizeUsage(u = {}) {
  const input = Number(u.input_tokens || 0);
  const cached = Number(u.cached_read_tokens || 0) + Number(u.cached_write_tokens || 0);
  const output = Number(u.output_tokens || 0);
  const thought = Number(u.thought_tokens || 0);
  const total = Number(u.total_tokens || 0);
  // Legacy ACP stored only fresh input. Detect it before mixing providers or turns.
  const legacy = cached > 0 && (input < cached || total >= input + cached + output);
  const totalInput = legacy ? input + cached : input;
  return {fresh: totalInput - cached, cached, totalInput, thought, output, total: total || totalInput + output};
}

function add(acc, usage) {
  for (const k of fields) acc[k] += usage[k];
}

function breakdown(u) {
  return [fmt(u.fresh),fmt(u.cached)+' ('+pct(u.cached,u.totalInput)+')',fmt(u.thought),fmt(u.output)];
}

function summary(usage) {
  const [fresh,cache,thought,out] = breakdown(usage);
  return `Новые вх. ${fresh} · Кэш ${cache} · Мысли ${thought} · Выход ${out}`;
}

export function tokenSummary(u) {
  return summary(normalizeUsage(u));
}

// Stream updates are cumulative within a turn. Only its last reading is billable.
function usageHistory(events, chat = false) {
  const history = new Map(), active = new Map();
  function finish(id, outcome, payload = {}) {
    const turn = active.get(id);
    active.delete(id);
    const usage = payload.usage || turn?.usage;
    const tools = Math.max(turn?.tools || 0, Number(payload.tool_calls_count || 0));
    const row = history.get(id) || {...normalizeUsage(), turns_completed:0, tool_calls:0};
    if (usage) add(row, normalizeUsage(usage));
    // Infer completion only for older journals that omitted the final event.
    const inferred = usage && !turn?.interrupted && (turn?.endedRun || (outcome === 'next' && tools));
    if (outcome === 'completed' || (outcome !== 'failed' && inferred)) row.turns_completed++;
    row.tool_calls += tools;
    history.set(id, row);
  }
  for (const ev of events) {
    const id = chat ? 'assistant' : ev.agent_id;
    switch (ev.type) {
      case 'user_message':
        if (!chat) break;
        // A new chat message also closes an interrupted legacy turn.
      case 'turn_started':
        if (active.has(id)) finish(id, 'next');
        active.set(id, {tools:0});
        break;
      case 'tool_call':
      case 'usage_update': {
        const turn = active.get(id) || {tools:0};
        if (ev.type === 'tool_call') turn.tools++;
        else turn.usage = parsePayload(ev).usage || turn.usage;
        active.set(id, turn);
        break;
      }
      case 'assistant_message':
      case 'turn_completed':
        finish(id, 'completed', parsePayload(ev));
        break;
      case 'turn_cancelled':
      case 'turn_failed':
      case 'turn_cancelled_or_failed':
        finish(id, 'failed', parsePayload(ev));
        break;
      case 'run_stopped':
      case 'run_failed':
      case 'run_paused':
        for (const turn of active.values()) turn.interrupted = true;
        break;
      case 'run_completed':
        // A late terminal event may still carry a more recent measurement.
        if (active.has(id)) active.get(id).endedRun = true;
        else if (active.size === 1) active.values().next().value.endedRun = true;
        break;
    }
  }
  for (const id of active.keys()) finish(id, 'open');
  return history;
}

export function chatUsage(events) {
  return summary(usageHistory(events, true).get('assistant') || normalizeUsage());
}

export function roleMetrics(run, events, selected) {
  const history = usageHistory(events);
  const sum = {...normalizeUsage(), turns_completed:0, tool_calls:0};
  const rows = Object.entries(run.agents || {}).map(([id,a]) => {
    const journal = history.get(id);
    const snapshot = normalizeUsage(a);
    // Prefer complete per-turn data over a mixed legacy snapshot. A truncated
    // journal may instead cover only the newest turns after a resume.
    const usage = journal?.total >= snapshot.total && (journal.totalInput || !snapshot.totalInput)
      ? journal : snapshot;
    const row = {...usage, model:a.model,
      turns_completed: Math.max(a.turns_completed || 0, journal?.turns_completed || 0),
      tool_calls: Math.max(a.tool_calls || 0, journal?.tool_calls || 0)};
    add(sum,row);
    sum.turns_completed += row.turns_completed;
    sum.tool_calls += row.tool_calls;
    return [id,row];
  });
  const m = run.metrics || {};
  const overall = normalizeUsage(m);
  const allocated = {...sum};
  sum.turns_completed = Math.max(sum.turns_completed,Number(m.total_turns || 0));
  sum.tool_calls = Math.max(sum.tool_calls,Number(m.total_tool_calls || 0));
  // Older snapshots can outlive the detailed journal. Keep the remainder visible.
  if (overall.total > allocated.total) {
    const remainder = {};
    for (const k of fields) sum[k] = Math.max(sum[k], overall[k]);
    sum.totalInput = sum.fresh + sum.cached;
    for (const k of [...fields,'turns_completed','tool_calls']) {
      remainder[k] = sum[k] - allocated[k];
    }
    rows.push(['Без разбивки',remainder]);
  }
  const quota = m.start_quota_pct != null && m.last_quota_pct != null
    ? ` · Квота ${fmt(m.start_quota_pct)}% → ${fmt(m.last_quota_pct)}%` : '';
  function line(id,row) {
    const cells = [id, row.model || '—',fmt(row.turns_completed),fmt(row.tool_calls),
      ...breakdown(row),pct(row.total,sum.total)];
    return `<tr class="${id === selected ? 'chosen' : ''}">${cells.map(v=>'<td>'+escapeHTML(String(v))+'</td>').join('')}</tr>`;
  }
  return `<section class="role-metrics"><strong>Σ ${fmt(sum.total)} токенов${quota}</strong>
    <table><thead><tr><th>Роль</th><th>Модель</th><th>Ходы</th><th>Вызовы</th><th>Новые вх.</th><th>Кэш (%)</th><th>Мысли</th><th>Выход</th><th>% доли</th></tr></thead>
    <tbody>${rows.map(([id,row])=>line(id,row)).join('')}</tbody><tfoot>${line('ИТОГО',sum)}</tfoot></table></section>`;
}

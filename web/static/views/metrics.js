import { escapeHTML } from '../markdown.js';
import { parsePayload } from '../api.js';

const fields = ['input_tokens','cached_read_tokens','thought_tokens','output_tokens','total_tokens'];
const fmt = n => Number(n || 0).toLocaleString('ru-RU');
const pct = (part,total) => total ? fmt(Math.round(1000*part/total)/10)+'%' : '—';

function add(acc,u) {
  for (const k of fields) acc[k] = (acc[k] || 0) + Number(u?.[k] || 0);
}

function breakdown(u) {
  const input = Number(u.input_tokens || 0);
  const cache = Number(u.cached_read_tokens || 0);
  return [fmt(Math.max(0,input-cache)),fmt(cache)+' ('+pct(cache,input)+')',fmt(u.thought_tokens),fmt(u.output_tokens)];
}

export function tokenSummary(u) {
  const [fresh,cache,thought,out] = breakdown(u);
  return `Новые вх. ${fresh} · Кэш ${cache} · Мысли ${thought} · Выход ${out}`;
}

export function chatUsage(events) {
  const total = {};
  for (const ev of events) {
    if (['assistant_message','turn_completed'].includes(ev.type)) add(total,parsePayload(ev.payload).usage);
  }
  return tokenSummary(total);
}

export function roleMetrics(run, events, selected) {
  const history = new Map();
  for (const ev of events) {
    if (ev.type !== 'turn_completed') continue;
    const p = parsePayload(ev.payload);
    const row = history.get(ev.agent_id) || {turns_completed:0,tool_calls:0};
    row.turns_completed++;
    row.tool_calls += Number(p.tool_calls_count || 0);
    add(row,p.usage);
    history.set(ev.agent_id,row);
  }
  const sum = {turns_completed:0,tool_calls:0};
  const rows = Object.entries(run.agents || {}).map(([id,a]) => {
    const row = {...a};
    // Resumed legacy runs may have only the newest turns in their snapshot.
    for (const k of [...fields,'turns_completed','tool_calls']) {
      row[k] = Math.max(Number(a[k] || 0),history.get(id)?.[k] || 0);
    }
    row.total_tokens ||= row.input_tokens + row.output_tokens;
    add(sum,row);
    sum.turns_completed += row.turns_completed;
    sum.tool_calls += row.tool_calls;
    return [id,row];
  });
  const allocated = {...sum};
  const m = run.metrics || {};
  for (const k of fields) sum[k] = Math.max(sum[k] || 0,Number(m[k] || 0));
  sum.turns_completed = Math.max(sum.turns_completed,Number(m.total_turns || 0));
  sum.tool_calls = Math.max(sum.tool_calls,Number(m.total_tool_calls || 0));
  // Older snapshots can outlive the detailed journal. Keep the remainder visible.
  if (sum.total_tokens > (allocated.total_tokens || 0)) {
    const remainder = {};
    for (const k of [...fields,'turns_completed','tool_calls']) {
      remainder[k] = sum[k] - (allocated[k] || 0);
    }
    rows.push(['Без разбивки',remainder]);
  }
  const quota = m.start_quota_pct != null && m.last_quota_pct != null
    ? ` · Квота ${fmt(m.start_quota_pct)}% → ${fmt(m.last_quota_pct)}%` : '';
  function line(id,row) {
    const cells = [id, row.model || '—',fmt(row.turns_completed),fmt(row.tool_calls),
      ...breakdown(row),pct(row.total_tokens,sum.total_tokens)];
    return `<tr class="${id === selected ? 'chosen' : ''}">${cells.map(v=>'<td>'+escapeHTML(String(v))+'</td>').join('')}</tr>`;
  }
  return `<section class="role-metrics"><strong>Σ ${fmt(sum.total_tokens)} токенов${quota}</strong>
    <table><thead><tr><th>Роль</th><th>Модель</th><th>Ходы</th><th>Вызовы</th><th>Новые вх.</th><th>Кэш (%)</th><th>Мысли</th><th>Выход</th><th>% доли</th></tr></thead>
    <tbody>${rows.map(([id,row])=>line(id,row)).join('')}</tbody><tfoot>${line('ИТОГО',sum)}</tfoot></table></section>`;
}

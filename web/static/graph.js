import { escapeHTML } from './markdown.js';
import { sessionCode } from './views/navigation.js';
import {
  state,
  parsePayload,
  statusLabel,
  normalizeAutonomyUI,
  getActiveProfileTiers,
  accessNames,
} from './api.js';

function layers(ids, entry, adjacency) {
  const left = new Set(ids);
  const levels = [];
  let queue = [entry];
  while (left.size) {
    const level = [...new Set(queue)].filter((id) => left.delete(id));
    if (!level.length) {
      queue = [left.values().next().value];
      continue;
    }
    levels.push(level);
    queue = level.flatMap((id) => adjacency[id] || []);
  }
  return levels;
}

const two = (n) => String(n).padStart(2, '0');
let serial = 0;

function sheetStamp(team, run, count) {
  if (run.id) {
    const board = run.artifacts ?? (state.activeRunId === run.id ? state.runArtifacts : []);
    const rev = board.reduce((max, item) => Math.max(max, Number(item.revision) || 0), 0);
    return { shortCode: sessionCode('runs', run.id), rev };
  }
  const initials = (team?.id || '').split(/[-_]+/).map(part => part[0]).join('').toUpperCase().slice(0, 3);
  return { shortCode: (initials || 'TM') + '-' + two(count), rev: 1 };
}

// Store journals append each unique message before its delivery. Retain
// only outstanding IDs and counters, never the message bodies.
export class GraphSummary {
  pairs = new Map();
  context = new Map();
  pending = new Map();
  outstanding = new Map();
  tools = new Map();
  cursor = 0;

  append(ev) {
    const id = ev.agent_id;
    if (ev.type === 'message_queued') {
      const {from = id, to, message_id} = parsePayload(ev);
      if (message_id && this.outstanding.has(message_id)) return;
      const key = JSON.stringify([from || id, to]);
      const pair = this.pairs.get(key) || {from:from || id, to, count:0, queued:0};
      this.pairs.set(key, pair);
      pair.count++;
      if (message_id) {
        this.outstanding.set(message_id, pair);
        pair.queued++;
        this.pending.set(to, (this.pending.get(to) || 0) + 1);
      }
    } else if (ev.type === 'message_delivered') {
      const p = parsePayload(ev);
      const ids = p.message_ids || [];
      const target = p.agent_id || id;
      const last = this.outstanding.get(ids.at(-1));
      this.context.set(target, last);
      for (const mid of ids) {
        const pair = this.outstanding.get(mid);
        if (!pair) continue;
        this.outstanding.delete(mid);
        pair.queued--;
        const left = this.pending.get(pair.to) - 1;
        if (left) this.pending.set(pair.to, left);
        else this.pending.delete(pair.to);
      }
    } else if (ev.type === 'turn_completed' || ev.type === 'turn_cancelled_or_failed') {
      this.context.delete(id);
      this.tools.delete(id);
    } else if (ev.type === 'tool_call' || ev.type === 'tool_call_update') {
      const p = parsePayload(ev);
      const current = this.tools.get(id);
      if (ev.type === 'tool_call' || current?.tool_call_id === p.tool_call_id) {
        const tool = ev.type === 'tool_call' ? p : {...current, ...p};
        const {tool_name, tool_status, tool_call_id} = tool;
        this.tools.set(id, {tool_name, tool_status, tool_call_id});
      }
    }
  }
}

// Snapshot replacement creates a new array. Weak keys let old runs go.
const summaries = new WeakMap();
function summarize(events) {
  let summary = summaries.get(events);
  if (!summary || summary.cursor > events.length) {
    summary = new GraphSummary();
    summaries.set(events, summary);
  }
  while (summary.cursor < events.length) summary.append(events[summary.cursor++]);
  return summary;
}

// Persisted topology owns membership and routing. Legacy runs use snapshot
// membership with catalog ordering and routing, previews use the template.
export function graphTopology(team, run, hideRetired = false) {
  const topology = Array.isArray(run.topology?.members) ? run.topology : null;
  if (topology) team = topology;
  const members = new Map((team?.members || []).map(m => [m.id, m]));
  const agents = run.agents ?? {};
  const all = topology ? [...members.keys()] : [...new Set([...members.keys(), ...Object.keys(agents)])]
    .filter(id => id && (run.agents == null || Object.hasOwn(agents, id)));
  const retired = new Set(all.filter(id => members.get(id)?.retired_at ||
    agents[id]?.retired_at || agents[id]?.status === 'retired'));
  const ids = hideRetired ? all.filter(id => !retired.has(id)) : all;
  const entry = topology?.entry || run.entry_agent_id || team?.entry;
  const present = new Set(ids);
  const adj = Object.fromEntries(ids.map(id => {
    const m = members.get(id) || agents[id];
    const peers = retired.has(id)
      ? (m.last_peers?.length ? m.last_peers : [m.parent_role])
      : team?.adjacency?.[id] || [];
    return [id, peers.filter(peer => present.has(peer))];
  }));
  return {ids, entry, adj, members, agents, retired, topology};
}

export function teamSheet(team, run = {}, events = [], selected, mini = false) {
  const {ids, entry, adj, members, agents, retired, topology} = graphTopology(team, run, !mini && state.hideRetiredRoles);
  if (!ids.length) return '';
  // Without a catalog, group disconnected participants into one lane column.
  const levels = !topology && !team && ids.length > 1 && ids.includes(entry)
    ? [[entry], ids.filter(id => id !== entry)] : layers(ids, entry, adj);
  const tiers = getActiveProfileTiers();
  const {pairs, context, pending, tools} = events instanceof GraphSummary ? events : summarize(events);
  const active = id => ['running','thinking','tool'].includes(agents[id]?.status);
  const nodes = levels.flatMap((level, stage) =>
    level.map((id, lane) => {
      const a = { ...members.get(id), ...run.member_overrides?.[id], ...agents[id] };
      const access = normalizeAutonomyUI(a.autonomy || run.autonomy || team?.defaults?.autonomy);
      const key = retired.has(id) ? "retired" : a.status || 'idle';
      const persona = a.persona_id || a.persona;
      const tier = a.tier || state.catalog.personas.find((p) => p.id === persona)?.default_tier || 'coder';
      const model = a.model || tiers[tier]?.model || a.backend || tier;
      let label = run.status ? statusLabel(key) : (id === entry ? 'Вход · ' : '') + (persona || tier);
      let icon = key.startsWith('waiting')
        ? '?'
        : key === 'completed'
          ? '✓'
          : key === 'failed'
            ? '×'
            : key === 'idle'
              ? '○'
              : '●';
      if (key.startsWith('waiting')) label = 'Ждёт ответа';
      if (retired.has(id)) { icon = "✓"; label = "В архиве"; }
      else if (active(id)) {
        const finished = ['completed','failed','cancelled'].includes(tools.get(id)?.tool_status);
        const tool = !finished && (tools.get(id)?.tool_name || a.current_tool);
        icon = tool ? '⚙' : '●';
        label = tool || 'Думает · ход ' + (Number(a.turns_completed || 0)+1);
      } else if (pending.has(id) && ['idle','hibernated'].includes(key)) {
        icon = '◷';
        label = 'В очереди (' + pending.get(id) + ')';
      }
      const badge = retired.has(id) ? 'Завершён' : a.scope === 'temporary' ? 'Врем.'
        : ['spawned','user'].includes(a.origin) ? '+Динам.' : '';
      return { badge, retired: retired.has(id), id, stage, lane, roleTitle: '@' + id, model, access, state: { key, icon, label } };
    }),
  );
  const stages = new Map(nodes.map((a) => [a.id, a.stage]));
  const links = new Map();
  function add(from, to, message) {
    if (!stages.has(from) || !stages.has(to) || from === to) return;
    const key = JSON.stringify([from, to]);
    if (topology && message && !links.has(key)) return;
    const edge = links.get(key) || { retired: retired.has(from) || retired.has(to), from, to, isCycleBackEdge: stages.get(to) <= stages.get(from) };
    if (message) {
      edge.count = message.count;
      edge.queued = message.queued;
      edge.active = context.get(to) === message && active(to);
    }
    links.set(key, edge);
  }
  for (const id of ids) for (const peer of adj[id] || []) add(id, peer);
  for (const m of pairs.values()) add(m.from,m.to,m);
  const data = {
    agents: nodes,
    edges: [...links.values()],
    status: run.status,
    ...sheetStamp(team, run, nodes.length),
  };
  return blueprint(
    data,
    mini ? 376 : Math.min(940, levels.length * 224 + 48),
    mini,
    selected,
    mini ? 'jump-run' : run.status ? 'filter-agent' : 'sheet-node',
    run.id,
  );
}

export function graph(run, team, events, selected) {
  return `<section class="canvas" tabindex="0" aria-label="Граф команды. Для прокрутки используйте стрелки"><div class="plane">${teamSheet(team, run, events, selected) || 'Участников пока нет'}</div></section>`;
}

document.addEventListener('keydown', (e) => {
  if (e.target.matches('.node') && ['Enter', ' '].includes(e.key)) {
    e.preventDefault();
    e.target.dispatchEvent(new MouseEvent('click', { bubbles: true }));
  }
});

// All coordinates are in CSS pixels. Keep node geometry on the paper grid.
function blueprint(data, width, mini, selected, action, runId) {
  const nodes = data.agents;
  const edges = data.edges;
  const cols = 1 + Math.max(...nodes.map((a) => a.stage));
  const counts = Array.from({ length: cols }, (_, i) => nodes.filter((a) => a.stage === i).length);
  const rows = Math.max(...counts);
  const grid = mini ? 4 : 8;
  const snap = (v) => Math.floor(v / grid) * grid;
  const narrow = !mini && cols === 3 && nodes.length <= 5;
  if (narrow) width = 552;
  const margin = mini ? 24 : narrow ? 16 : 48;
  const w = mini ? 72 : Math.max(152, Math.min(184, snap((width - 2 * margin - 64 * (cols - 1)) / cols)));
  const gap = mini
    ? 32
    : Math.max(32, Math.min(80, snap((width - 2 * margin - cols * w) / Math.max(1, cols - 1))));
  const span = cols * w + (cols - 1) * gap;
  const W = Math.max(Math.floor(width), span + margin * 2);
  const compact = rows > 4 || action === 'filter-agent' && nodes.some(node => node.id === selected) && state.mode === 'split';
  const lane = mini ? 36 : compact ? 80 : 96;
  const h = mini ? 24 : 64;
  const top = mini ? 20 : compact ? 40 : rows === 3 ? 48 : 64;
  const bottom = top + h + (rows - 1) * lane;
  const H = bottom + (mini ? 32 : compact ? 72 : rows === 3 ? 64 : 88);
  const inset = mini || narrow ? 12 : 24;
  const x = (stage) => snap((W - span) / 2) + stage * (w + gap);
  const y = (row) => top + row * lane;
  const pos = new Map(
    nodes.map((a) => [
      a.id,
      {
        x: x(a.stage),
        y: y(a.lane + (rows > 4 && !mini ? 0 : (rows - counts[a.stage]) / 2)),
      },
    ]),
  );
  const prefix = mini ? 'mini' + ++serial + '-' : action + '-';
  const pattern = (
    size,
    gridClass,
  ) => `<pattern id="${prefix}${size}" width="${size}" height="${size}" patternUnits="userSpaceOnUse">
    <path d="M.5 ${size}V.5H${size}" fill="none" stroke="currentColor" class="${gridClass}"/></pattern>`;
  const field = [grid, grid * 5]
    .map(
      (s) =>
        `<rect x="${inset}" y="${inset}" width="${W - 2 * inset}" height="${H - 2 * inset}" fill="url(#${prefix}${s})"/>`,
    )
    .join('');
  const zone = (x, y, t) => `<text class="t-zone" x="${x}" y="${y}" text-anchor="middle">${t}</text>`;
  const crosses = [inset, W - inset]
    .flatMap((cx) =>
      [inset, H - inset].map((cy) => `<path d="M${cx - 4} ${cy}h8M${cx} ${cy - 4}v8" stroke="currentColor"/>`),
    )
    .join('');
  const joints = new Set();

  const labels = new Set();
  function wire(e) {
    const a = pos.get(e.from),
      b = pos.get(e.to);
    const start = a.x + w,
      end = b.x,
      sy = a.y + h / 2,
      ey = b.y + h / 2;
    const mid = start + gap / 2,
      back = e.isCycleBackEdge;
    const offset = mini ? 6 : 14;
    // Route links that skip columns below the intervening cards.
    const long = Math.abs(b.x - a.x) > w + gap;
    const bus = bottom + (mini ? 6 : 16);
    const d =
      a.x === b.x
        ? `M${start} ${sy}h${offset}V${ey}H${start}`
        : long
          ? back
            ? `M${a.x} ${sy + offset}h${-gap / 3}V${bus}H${b.x + w + gap / 3}V${ey + offset}H${b.x + w}`
            : `M${start} ${sy}H${mid}V${bus}H${end - gap / 2}V${ey}H${end - 4}`
        : back
          ? `M${a.x} ${sy + offset}H${a.x - gap / 3}V${ey + offset}H${b.x + w}`
          : `M${start + 4} ${sy}H${mid}V${ey}H${end - 4}`;
    // Use the branch next to a leaf, separating inbound and return
    // counts vertically. Shared branches expose extra counts via title.
    const branch = back ? a : b;
    const labelX = branch.x - gap / 2;
    const ty = back ? sy + 26 : ey - 6;
    const slot = labelX + ',' + ty;
    const count = '×' + e.count + (e.queued ? ' +' + e.queued : '');
    const badge = a.x !== b.x && !mini && e.count != null && !labels.has(slot)
      && branch.x >= gap && count.length * 7 <= gap - 6;
    if (badge) labels.add(slot);
    const title = escapeHTML(e.from + ' → ' + e.to + (e.count ? ' ' + count : ''));
    const live = e.active && !['completed','stopped','failed','paused','paused_interrupted'].includes(data.status);
    const linked = e.from === selected || e.to === selected;
    if (!back) {
      if (edges.some((v) => v !== e && !v.isCycleBackEdge && v.from === e.from)) joints.add(mid + ',' + sy);
      if (edges.some((v) => v !== e && !v.isCycleBackEdge && v.to === e.to)) joints.add(mid + ',' + ey);
    }
    const marker = 'url(#' + prefix + 'arrow)';
    return `<path class="wire ${e.retired ? "retired" : ""} ${e.queued ? "queued" : e.count ? "used" : "unused"} ${linked ? 'linked' : ''} ${live ? 'live' : ''} ${back ? 'cycle' : ''}" d="${d}" marker-end="${marker}" ${e.bidirectional ? 'marker-start="' + marker + '"' : ''}><title>${title}</title></path>
      ${badge ? `<text class="t-data count" x="${labelX}" y="${ty}" text-anchor="middle">${count}</text>` : ''}
`;
  }
  function node(a, i) {
    const p = pos.get(a.id);
    const state = a.state;
    const num = 'U' + two(i + 1);
    const title = a.roleTitle + ' · ' + a.model + ' · ' + (accessNames[a.access] || a.access);
    const chosen = a.id === selected;
    const fit = (s, n) => escapeHTML(s.length > n ? s.slice(0, n - 1) + '…' : s);
    return `<g transform="translate(${p.x} ${p.y})" aria-pressed="${chosen}" class="node agent-card ${a.retired ? "retired" : ""} ${chosen ? 'lock' : ''} ${chosen ? 'selected' : ''} ${state.key.startsWith('waiting') ? 'waiting' : ['running','thinking','tool'].includes(state.key) ? 'working' : ''}"
      data-action="${action}" data-agent="${escapeHTML(a.id)}" data-id="${escapeHTML(mini ? runId : a.id)}" role="button" aria-label="${escapeHTML(title)}" tabindex="0">
      <title>${escapeHTML(title)}</title>
      <g class="node-k" data-access="${escapeHTML(a.access)}">
      <path class="selection" d="M-5 4v-9h9 M${w - 4} -5h9v9 M-5 ${h - 4}v9h9 M${w - 4} ${h + 5}h9v-9"/>
      <rect class="frame" width="${w}" height="${h}"/>
      <circle cy="${h / 2}" r="${mini ? 2 : 3.5}"><title>IN</title></circle>
      <circle cx="${w}" cy="${h / 2}" r="${mini ? 2 : 3.5}"><title>OUT</title></circle>
      ${
        mini
          ? `<text x="36" y="15" class="t-data" text-anchor="middle">${num}</text>`
          : `<rect class="node-head" width="${w}" height="20"/><path d="M0 20H${w}" stroke="currentColor" opacity=".28"/>
        <text x="10" y="14" class="t-data model ${a.badge ? "lifecycle" : ""}">${a.badge || num}</text>
        <text x="${w - 10}" y="14" text-anchor="end" class="t-data model">${fit(a.model, Math.floor((w - (a.badge ? 84 : 48)) / 6.3))}</text>
        <text x="10" y="38" class="t-role">${fit(a.roleTitle, Math.floor((w - 20) / 7.6))}</text>
        <text x="10" y="55" class="t-data"><tspan class="${escapeHTML(state.key)}">${state.icon}</tspan> ${fit(state.label, Math.floor((w - 32) / 6.3))}</text>`
      }
    </g></g>`;
  }
  return `<svg class="drawing ${mini ? 'mini' : ''}" width="${W}" height="${H}" viewBox="0 0 ${W} ${H}" aria-label="Схема связей">
    <defs>${pattern(grid, 'grid-minor')}${pattern(5 * grid, 'grid-major')}
      <marker id="${prefix}arrow" markerWidth="7" markerHeight="7" refX="7" refY="3.5" orient="auto-start-reverse" markerUnits="userSpaceOnUse">
        <path d="M0 0L7 3.5L0 7Z" fill="currentColor"/></marker></defs>
    ${field}<rect x="${inset}" y="${inset}" width="${W - inset * 2}" height="${H - inset * 2}" fill="none" stroke="currentColor" class="field-frame"/>
    ${crosses}${counts.map((_, i) => zone(x(i) + w / 2, inset / 2 + 3, String.fromCharCode(65 + i))).join('')}
    ${Array.from({ length: rows }, (_, i) => zone(inset / 2, y(i) + h / 2 + 3, mini ? i + 1 : two(i + 1))).join('')}
    <g>${edges.map(wire).join('')}
    ${Array.from(joints, (pair) => {
      const [x, y] = pair.split(',');
      return `<circle class="solder" cx="${x}" cy="${y}" r="${mini ? 2.3 : 3.5}"/>`;
    }).join('')}</g>${nodes.map(node).join('')}
    ${
      mini
        ? ''
        : `<rect x=".5" y=".5" width="${W - 1}" height="${H - 1}" fill="none" stroke="var(--sheet-frame)"/>
      <g transform="translate(${W - inset - 176} ${H - inset - 16})" class="t-data seal">
        <rect width="176" height="16"/><path d="M78 0V16M126 0V16"/>
        <text x="5" y="12">ЛИСТ ${escapeHTML(data.shortCode)}</text><text x="86" y="12">М 1:1</text><text x="151" y="12" text-anchor="middle">REV ${data.rev}</text></g>`
    }
  </svg>`;
}

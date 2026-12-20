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

export function teamSheet(team, run = {}, events = [], selected, mini = false) {
  const agents = run.agents || {};
  const members = new Map((team?.members || []).map((m) => [m.id, m]));
  const ids = [...new Set([...members.keys(), ...Object.keys(agents)])].filter(Boolean);
  if (!ids.length) return '';
  const entry = run.entry_agent_id || team?.entry;
  const adj = team?.adjacency || {};
  const levels = layers(ids, entry, adj);
  const tiers = getActiveProfileTiers();
  const nodes = levels.flatMap((level, stage) =>
    level.map((id, lane) => {
      const a = { ...members.get(id), ...run.member_overrides?.[id], ...agents[id] };
      const access = normalizeAutonomyUI(a.autonomy || run.autonomy || team?.defaults?.autonomy);
      const key = a.status || 'idle';
      const persona = a.persona_id || a.persona;
      const tier = a.tier || state.catalog.personas.find((p) => p.id === persona)?.default_tier || 'coder';
      const model = a.model || tiers[tier]?.model || a.backend || tier;
      const label = run.status ? statusLabel(key) : (id === entry ? 'Вход · ' : '') + (persona || tier);
      const icon = key.startsWith('waiting')
        ? '?'
        : key === 'completed'
          ? '✓'
          : key === 'failed'
            ? '×'
            : key === 'idle'
              ? '○'
              : '●';
      return { id, stage, lane, roleTitle: '@' + id, model, access, state: { key, icon, label } };
    }),
  );
  const stages = new Map(nodes.map((a) => [a.id, a.stage]));
  const links = new Map();
  function add(from, to, recent) {
    if (!stages.has(from) || !stages.has(to) || from === to) return;
    const key = JSON.stringify([from, to]);
    const edge = links.get(key) || { from, to, isCycleBackEdge: stages.get(to) <= stages.get(from) };
    if (recent) {
      edge.count = (edge.count || 0) + 1;
      edge.active = recent <= 3;
    }
    links.set(key, edge);
  }
  for (const id of ids) for (const peer of adj[id] || []) add(id, peer);
  const messages = events.filter((e) => e.type === 'message_queued' && parsePayload(e.payload).from !== 'user');
  messages.forEach((e, i) => {
    const p = parsePayload(e.payload);
    add(p.from || e.agent_id, p.to, messages.length - i);
  });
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
  return `<section class="canvas"><div class="plane">${teamSheet(team, run, events, selected) || 'Участников пока нет'}</div></section>`;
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
  const margin = mini ? 24 : 48;
  const w = mini ? 72 : Math.max(152, Math.min(184, snap((width - 2 * margin - 64 * (cols - 1)) / cols)));
  const gap = mini
    ? 32
    : Math.max(32, Math.min(80, snap((width - 2 * margin - cols * w) / Math.max(1, cols - 1))));
  const span = cols * w + (cols - 1) * gap;
  const W = Math.max(Math.floor(width), span + margin * 2);
  const compact = action === 'filter-agent' && nodes.some(node => node.id === selected) && state.mode === 'split';
  const lane = mini ? 36 : compact ? 80 : 96;
  const h = mini ? 24 : 64;
  const top = mini ? 20 : compact ? 40 : rows === 3 ? 48 : 64;
  const bottom = top + h + (rows - 1) * lane;
  const H = bottom + (mini ? 32 : compact ? 72 : rows === 3 ? 64 : 88);
  const inset = mini ? 12 : 24;
  const x = (stage) => snap((W - span) / 2) + stage * (w + gap);
  const y = (row) => top + row * lane;
  const pos = new Map(
    nodes.map((a) => [
      a.id,
      {
        x: x(a.stage),
        y: y(a.lane + (rows - counts[a.stage]) / 2),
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
  const pulses = [];
  function wire(e, index) {
    const a = pos.get(e.from),
      b = pos.get(e.to);
    const start = a.x + w,
      end = b.x,
      sy = a.y + h / 2,
      ey = b.y + h / 2;
    const mid = start + gap / 2,
      back = e.isCycleBackEdge,
      base = H - inset - (mini ? 8 : 24);
    const offset = mini ? 6 : 14;
    const d =
      a.x === b.x
        ? `M${start} ${sy}h${offset}V${ey}H${start}`
        : back
          ? `M${start} ${sy}h${gap / 3}V${base}H${end - gap / 3}V${ey}H${end}`
          : `M${start + 4} ${sy}H${mid}V${ey}H${end - 4}`;
    // A fan shares its trunk. Label each separate branch.
    const split = counts[nodes.find((n) => n.id === e.to).stage] > 1;
    const tx =
      a.x === b.x ? start + offset : back ? (start + end) / 2 : split ? (mid + end) / 2 : (start + mid) / 2;
    const ty = a.x === b.x ? (sy + ey) / 2 : back ? base : split ? ey : sy;
    const live = e.active && ['running', 'wrapping_up'].includes(data.status);
    const linked = e.from === selected || e.to === selected;
    if (!back) {
      if (edges.some((v) => v !== e && !v.isCycleBackEdge && v.from === e.from)) joints.add(mid + ',' + sy);
      if (edges.some((v) => v !== e && !v.isCycleBackEdge && v.to === e.to)) joints.add(mid + ',' + ey);
    }
    if (live)
      pulses.push(
        `<circle class="pulse" r="${mini ? 2 : 3}"><animateMotion dur="2.4s" begin="-${index * 0.35}s" repeatCount="indefinite" path="${d}"/></circle>`,
      );
    const marker = 'url(#' + prefix + 'arrow)';
    return `<path class="wire ${linked ? 'linked' : ''} ${live ? 'live' : ''} ${back ? 'cycle' : ''}" d="${d}" marker-end="${marker}" ${e.bidirectional ? 'marker-start="' + marker + '"' : ''}/>
      ${!mini && e.count != null ? `<text class="t-data count" x="${tx}" y="${ty - 6}" text-anchor="middle">×${e.count}</text>` : ''}
`;
  }
  function node(a, i) {
    const p = pos.get(a.id);
    const state = a.state;
    const num = 'U' + two(i + 1);
    const title = a.roleTitle + ' · ' + a.model + ' · ' + (accessNames[a.access] || a.access);
    const chosen = a.id === selected;
    const fit = (s, n) => escapeHTML(s.length > n ? s.slice(0, n - 1) + '…' : s);
    return `<g transform="translate(${p.x} ${p.y})" aria-pressed="${chosen}" class="node agent-card ${chosen ? 'lock' : ''} ${chosen ? 'selected' : ''} ${state.key === 'waiting_user' ? 'waiting' : ''}"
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
        <text x="10" y="14" class="t-data model">${num}</text>
        <text x="${w - 10}" y="14" text-anchor="end" class="t-data model">${fit(a.model, Math.floor((w - 48) / 6.3))}</text>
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
    ${edges.map(wire).join('')}
    ${Array.from(joints, (pair) => {
      const [x, y] = pair.split(',');
      return `<circle class="solder" cx="${x}" cy="${y}" r="${mini ? 2.3 : 3.5}"/>`;
    }).join('')}${pulses.join('')}${nodes.map(node).join('')}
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

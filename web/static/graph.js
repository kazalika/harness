import { icon } from './icons.js';
import { escapeHTML as esc } from './markdown.js';
import { parsePayload, statusLabel, toolLabel, normalizeAutonomyUI, accessNames } from './api.js';

function layers(ids, entry, adjacency) {
  const left = new Set(ids);
  const levels = [];
  let queue = [entry];
  while (left.size) {
    const level = [...new Set(queue)].filter(id => left.delete(id));
    if (!level.length) {
      queue = [left.values().next().value];
      continue;
    }
    levels.push(level);
    queue = level.flatMap(id => adjacency[id] || []);
  }
  return levels;
}

export function graph(run, ids, adjacency, events, selected) {
  if (!ids.length) return '<section class="canvas"><div class="empty-state">Участников пока нет</div></section>';
  const levels = layers(ids, run.entry_agent_id, adjacency);
  const height = Math.max(...levels.map(l => l.length)) * 124;
  // Leave room for rightward arcs even when both endpoints share a column.
  const rightEdge = (levels.length - 1) * 310 + 116 + 98;
  let width = rightEdge + 64 + 18;
  const positions = new Map();
  levels.forEach((level, i) => level.forEach((id, j) => positions.set(id, {
    x: i * 310 + 116, y: height / 2 + (j - (level.length - 1) / 2) * 124
  })));

  const edges = new Map();
  function link(from, to, message) {
    if (!positions.has(from) || !positions.has(to) || from === to) return;
    const key = JSON.stringify([from, to]);
    const reverse = JSON.stringify([to, from]);
    if (!message && edges.has(reverse)) {
      edges.get(reverse).both = true;
      return;
    }
    if (message && !edges.get(reverse)?.count) edges.delete(reverse);
    const edge = edges.get(key) || {from, to, count: 0};
    if (message) {
      edge.count++;
      edge.recent = message;
    }
    edges.set(key, edge);
  }
  for (const id of ids) for (const peer of adjacency[id] || []) link(id, peer);
  const messages = events.filter(e => e.type === 'message_queued' && parsePayload(e.payload).from !== 'user');
  messages.forEach((e, i) => {
    const p = parsePayload(e.payload);
    link(p.from || e.agent_id, p.to, messages.length - i);
  });

  // Route longer arcs outside shorter ones. Each direction starts 8px
  // from the center and gets its own set of ports within the card.
  const ports = new Map();
  for (const edge of edges.values()) {
    const a = positions.get(edge.from), b = positions.get(edge.to);
    if (a.x !== b.x) continue;
    for (const [node, peer, key] of [[a,b,'startY'], [b,a,'endY']]) {
      const side = Math.sign(peer.y - node.y);
      const group = node.x + ':' + node.y + ':' + side;
      if (!ports.has(group)) ports.set(group, []);
      ports.get(group).push({edge, key, node, side, span: Math.abs(peer.y - node.y)});
    }
  }
  for (const group of ports.values()) {
    const step = Math.min(16, 28 / Math.max(1, group.length - 1));
    group.sort((a,b) => b.span - a.span);
    group.forEach(({edge, key, node, side}, i) => {
      edge[key] = node.y + side * (8 + i * step);
    });
  }

  const lines = [], badges = [];
  for (const {from,to,count,both,recent,startY,endY} of edges.values()) {
    const a = positions.get(from), b = positions.get(to);
    const dir = Math.sign(b.x - a.x) || 1;
    const same = a.x === b.x;
    const x = a.x + dir * 98, end = b.x + (same ? 98 : -dir * 98);
    const bend = same ? 52 + Math.abs(a.y - b.y) / 8 : Math.abs(end-x)/2;
    const offset = count && edges.has(JSON.stringify([to,from])) ? dir * 14 : 0;
    const y = startY ?? a.y + offset, last = endY ?? b.y + offset;
    // The cubic reaches 3/4 of its control-point displacement at t = 1/2.
    if (same) width = Math.max(width, Math.ceil(x + .75 * bend + 14 + 12));
    const d = `M${x} ${y} C${x+dir*bend} ${y} ${end+(same?1:-dir)*bend} ${last} ${end} ${last}`;
    const active = recent <= 3;
    const live = active && ['running','wrapping_up'].includes(run.status);
    const marker = active ? 'signal' : 'wire';
    lines.push(`<path class="${marker}" d="${d}" marker-end="url(#${marker})" ${both && !count ? 'marker-start="url(#wire)"' : ''}/>${live ? `<path class="pulse" pathLength="100" d="${d}"/>` : ''}`);
    if (count) badges.push(`<g transform="translate(${(x+end)/2+(same?.75*bend:0)},${(y+last)/2})"><title>${esc(from)} → ${esc(to)}</title><rect x="-14" y="-10" width="28" height="20" rx="10"/><text text-anchor="middle" y="4">${count}</text></g>`);
  }

  const cards = ids.map(id => {
    const {x,y} = positions.get(id);
    const a = run.agents?.[id] || {};
    const status = a.status === 'waiting_approval' ? 'waiting_permission' : a.status || 'idle';
    const access = normalizeAutonomyUI(a.autonomy || run.autonomy);
    const accessIcon = access === 'full-auto' ? 'lockOpen' : access === 'supervised' ? 'shield' : 'folder';
    return `<button class="agent-card ${selected === id ? 'chosen' : ''}" data-action="filter-agent" data-agent="${esc(id)}" style="left:${x-98}px;top:${y-50}px">
      <strong title="@${esc(id)}">${icon(id === run.entry_agent_id ? 'nodes':'agent')}<span>@${esc(id)}</span><i title="${esc(accessNames[access] || access)}" data-access="${esc(access)}">${icon(accessIcon)}</i></strong>
      <span class="status ${esc(status)}">${esc(status === 'tool' && a.current_tool ? 'Вызов · '+toolLabel(a.current_tool) : statusLabel(status))}</span>
      <small title="${esc(a.model || '')}">${esc(a.model || a.backend || '—')}</small></button>`;
  });
  return `<section class="canvas"><div class="plane" style="width:${width}px;height:${height}px">
    <svg width="${width}" height="${height}" fill="none"><defs>${['wire','signal'].map(k => `<marker id="${k}" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto-start-reverse"><path d="M1 1L7 4L1 7" class="${k}"/></marker>`).join('')}</defs>${lines.join('')}${badges.join('')}</svg>${cards.join('')}</div></section>`;
}

import { escapeHTML, renderMarkdown } from '../markdown.js';
import { state, isFullAccess, formatAutonomyBadge } from '../api.js';

const KIND_LABELS = {
  team: { singular: 'Команда', plural: 'Команды', create: '+ Новая команда', empty: 'команду' },
  persona: { singular: 'Персона', plural: 'Персоны', create: '+ Новая персона', empty: 'персону' },
  skill: { singular: 'Скилл', plural: 'Скиллы', create: '+ Новый скилл', empty: 'скилл' },
};

function kindMeta(kind) {
  return KIND_LABELS[kind] || KIND_LABELS.team;
}

function getLibraryList(kind) {
  if (kind === 'persona') return state.catalog.personas || [];
  if (kind === 'skill') return state.catalog.skills || [];
  return state.catalog.teams || [];
}

function starterTemplateForKind(kind) {
  if (kind === 'persona') {
    return `---
id: custom-specialist
name: "Профильный специалист"
description: "Узкоспециализированный эксперт и ревьюер предметной области."
default_tier: reasoning
default_effort: ""
workspace_access: readonly
preferred_workspace_mode: shared
suggested_skills: []
---

# Роль и принципы
Ты — профильный специалист. Внимательно изучай артефакты на доске и формулируй замечания кратко и по существу.
`;
  }
  if (kind === 'skill') {
    return `---
name: custom-skill
description: >-
  Кратко опишите, какую задачу решает этот скилл и когда агенту следует его прочитать.
required_env: []
---

# Инструкции
Пошаговое переносимое руководство по выполнению задачи.
`;
  }
  return `id: custom-team
name: "Инженерная команда"
description: "Компактная пара из ведущего координатора и разработчика."

entry: lead

topology:
  mode: directed
  edges:
    - lead <-> coder

defaults:
  autonomy: workspace-auto
  unattended: false
  stop_condition: on_complete
  budgets:
    max_wall_time: 45m
    max_total_turns: 20
    max_tool_calls: 250
    min_quota_remaining_pct: 10
    wrapup_reserve_time: 5m
    wrapup_reserve_turns: 2
    max_concurrency: 2
    max_active_processes: 2
    max_unproductive_pairs: 3

members:
  - id: lead
    persona: product-lead
    tier: reasoning
    session_scope: persistent
    workspace_mode: shared
    workspace_access: readonly
    can_complete: true
    skills: []

  - id: coder
    persona: pragmatic-coder
    tier: coder
    session_scope: persistent
    workspace_mode: shared
    workspace_access: readwrite
    can_complete: false
    skills: []
`;
}

function selectLibraryEntity(kind, id) {
  state.libraryKind = kind;
  state.creatingEntity = false;
  state.validationResult = null;
  const list = getLibraryList(kind);
  const found = list.find((x) => x.id === id) || list[0] || null;
  if (found) {
    state.selectedEntityId = found.id;
    state.editorId = found.id;
    state.editorContent = found.raw_content || '';
  } else {
    state.selectedEntityId = null;
    state.creatingEntity = true;
    state.editorId = '';
    state.editorContent = starterTemplateForKind(kind);
  }
}

function renderTeamGraphSVG(team) {
  const members = team.members || [];
  if (members.length === 0) return '';
  const W = 396;
  const H = Math.ceil(members.length / 2) * 84;
  const coords = Object.create(null);
  members.forEach((m, idx) => {
    const slot = idx + members.length % 2;
    coords[m.id] = {
      x: !idx && slot ? W / 2 : slot % 2 ? W - 92 : 92,
      y: 42 + Math.floor(slot / 2) * 84,
    };
  });

  const adj = team.adjacency || {};
  const drawnPairs = new Set();
  const lines = [];
  for (const fromId of Object.keys(adj)) {
    for (const toId of adj[fromId] || []) {
      const p1 = coords[fromId];
      const p2 = coords[toId];
      if (!p1 || !p2) continue;
      const pairKey = [fromId, toId].sort().join('|');
      if (drawnPairs.has(pairKey)) continue;
      const isBidir = (adj[toId] || []).includes(fromId);
      drawnPairs.add(pairKey);
      lines.push(
        `<line x1="${p1.x}" y1="${p1.y}" x2="${p2.x}" y2="${p2.y}" stroke="${isBidir ? 'var(--text-muted)' : '#f59e0b'}" stroke-width="2" stroke-opacity="0.7" />`
      );
    }
  }

  const nodes = members.map((m) => {
    const pt = coords[m.id];
    const isEntry = m.id === team.entry;
    return `
      <g transform="translate(${pt.x}, ${pt.y})">
        <rect x="-80" y="-20" width="160" height="40" rx="8" fill="${isEntry ? 'var(--bg-hover)' : 'var(--bg-panel)'}" stroke="${isEntry ? 'var(--text)' : 'var(--border-strong)'}" stroke-width="${isEntry ? '2' : '1.5'}" />
        <text x="0" y="-2" text-anchor="middle" fill="var(--text)" font-size="11.5" font-weight="700" font-family="monospace">@${escapeHTML(m.id)}${isEntry ? ' ★' : ''}</text>
        <text x="0" y="13" text-anchor="middle" fill="var(--text-muted)" font-size="12" font-family="sans-serif">${escapeHTML(m.tier || m.model || 'coder')}</text>
      </g>
    `;
  }).join('');

  return `
    <div class="topology-svg-wrap">
      <svg width="${W}" height="${H}" viewBox="0 0 ${W} ${H}" xmlns="http://www.w3.org/2000/svg">
        ${lines.join('')}
        ${nodes}
      </svg>
    </div>
  `;
}

function renderLibraryView() {
  const list = getLibraryList(state.libraryKind);
  const current = !state.creatingEntity ? list.find((x) => x.id === state.selectedEntityId) : null;
  const meta = kindMeta(state.libraryKind);

  let inspectorHTML = `<div class="empty-state">Опишите ${escapeHTML(meta.empty)} в редакторе справа и нажмите «Сохранить».</div>`;
  if (current) {
    if (state.libraryKind === 'team') {
      const rows = (current.members || []).map((m) => `
        <tr>
          <td><code>@${escapeHTML(m.id)}</code>${m.id === current.entry ? ' ★' : ''}</td>
          <td>${escapeHTML(m.persona)}</td>
          <td><span class="badge">${escapeHTML(m.tier || m.model || 'coder')}</span></td>
          <td><code>${escapeHTML(m.workspace_access || 'readwrite')}</code> / <code>${escapeHTML(m.workspace_mode || 'shared')}</code>${m.autonomy ? ` · <span class="badge ${isFullAccess(m.autonomy) ? 'badge-full-access' : ''}">${escapeHTML(formatAutonomyBadge(m.autonomy))}</span>` : ''}<small>${escapeHTML(m.session_scope || 'persistent')}</small></td>
        </tr>
      `).join('');

      inspectorHTML = `
        <div>
          <h3 style="margin:0 0 4px;">${escapeHTML(current.name)}</h3>
          <p style="margin:0 0 12px;color:var(--text-muted);font-size:13px;">${escapeHTML(current.description)}</p>
        </div>
        ${renderTeamGraphSVG(current)}
        <div style="overflow-x:auto;">
          <table style="width:100%;border-collapse:collapse;font-size:12px;text-align:left;">
            <thead>
              <tr style="border-bottom:1px solid var(--border);color:var(--text-muted);">
                <th style="padding:6px;">Роль</th>
                <th style="padding:6px;">Персона</th>
                <th style="padding:6px;">Профиль</th>
                <th style="padding:6px;">Рабочая среда</th>
              </tr>
            </thead>
            <tbody>${rows}</tbody>
          </table>
        </div>
      `;
    } else {
      inspectorHTML = `
        <div>
          <h3 style="margin:0 0 4px;">${escapeHTML(current.name || current.id)}</h3>
          <p style="margin:0 0 10px;color:var(--text-muted);font-size:13px;">${escapeHTML(current.description || '')}</p>
          <div style="display:flex;gap:6px;flex-wrap:wrap;margin-bottom:12px;">
            ${current.default_tier ? `<span class="badge">tier: ${escapeHTML(current.default_tier)}</span>` : ''}
            ${current.workspace_access ? `<span class="badge">access: ${escapeHTML(current.workspace_access)}</span>` : ''}
            ${current.default_autonomy ? `<span class="badge ${isFullAccess(current.default_autonomy) ? 'badge-full-access' : ''}">доступ: ${escapeHTML(formatAutonomyBadge(current.default_autonomy))}</span>` : ''}
            ${(current.required_env || []).map((e) => `<span class="badge">env: ${escapeHTML(e)}</span>`).join('')}
          </div>
          <hr class="md-hr">
          <div class="md-body">${renderMarkdown(current.body || '')}</div>
        </div>
      `;
    }
  }

  let validationHTML = '';
  if (state.validationResult) {
    if (state.validationResult.valid) {
      validationHTML = `<div class="validation-box validation-ok">✓ Конфигурация корректна — 0 ошибок схемы, топологии и переносимости.</div>`;
    } else {
      const issues = (state.validationResult.issues || []).map((iss) =>
        `<li>${escapeHTML(iss.entity_id ? `[${iss.entity_kind}:${iss.entity_id}] ` : '')}${escapeHTML(iss.message)}</li>`
      ).join('');
      validationHTML = `<div class="validation-box validation-err"><strong>Ошибки проверки:</strong><ul style="margin:6px 0 0;padding-left:18px;">${issues}</ul></div>`;
    }
  }

  return `
    <div class="library-split">
      <div class="library-card">
        <div class="library-card-hdr">
          <span>${current ? `${escapeHTML(meta.singular)}: ${escapeHTML(current.id)}` : `Предпросмотр (${escapeHTML(meta.singular.toLowerCase())})`}</span>
          ${current && current.file_path ? `<span class="cwd-pill" title="${escapeHTML(current.file_path)}">${escapeHTML(current.file_path)}</span>` : ''}
        </div>
        <div class="library-card-body">${inspectorHTML}</div>
      </div>

      <div class="library-card">
        <div class="library-card-hdr">
          <span>Исходный код YAML / Markdown</span>
          <div style="display:flex;gap:6px;">
            <button type="button" class="btn btn-sm" data-action="validate-entity">Проверить</button>
            <button type="button" class="btn btn-sm btn-primary" data-action="save-entity">Сохранить</button>
          </div>
        </div>
        <div class="library-card-body">
          <div style="display:flex;align-items:center;gap:8px;">
            <label for="lib-entity-id" style="font-size:12px;font-weight:600;color:var(--text-muted);">ID (slug):</label>
            <input id="lib-entity-id" type="text" class="mono-input" style="flex:1;" value="${escapeHTML(state.editorId)}" placeholder="lowercase-slug-id" ${!state.creatingEntity ? 'readonly' : ''}>
          </div>
          ${validationHTML}
          <textarea id="lib-editor-content" class="code-editor" spellcheck="false">${escapeHTML(state.editorContent)}</textarea>
        </div>
      </div>
    </div>
  `;
}

function capitalize(s) {
  return s ? s[0].toUpperCase() + s.slice(1) : '';
}


export { getLibraryList, selectLibraryEntity, starterTemplateForKind, renderLibraryView, capitalize, kindMeta };

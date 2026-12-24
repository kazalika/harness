import {picker} from './picker.js';
import { escapeHTML as esc } from '../markdown.js';
import { icon } from '../icons.js';
import { state, effortNames, providerNames, accessNames, getActiveProfileTiers, getAllAvailableModels, getModelsForBackend, defaultModelForBackend } from '../api.js';

export function field(key, label, value, options, labels = {}) {
  const base = options.filter(Boolean);
  const choices = value && !base.includes(value) ? [value, ...base] : [...new Set(base)];
  return `<label>${label}${picker(`data-field="${key}" name="${key}"`, `${choices.map(v =>
    `<option value="${esc(v)}" ${v === value ? 'selected' : ''}>${esc(Object.hasOwn(labels,v) ? labels[v] : v)}</option>`).join('')}`, `${label}`)}</label>`;
}

export function models(backend, model) {
  return field('model','Модель',model || defaultModelForBackend(backend),getModelsForBackend(backend).map(m => m.id));
}

export function roleCard(m, team) {
  const persona = m.persona || m.persona_id;
  const tier = getActiveProfileTiers()[m.tier || state.catalog.personas.find(p => p.id === persona)?.default_tier || 'coder'] || {};
  const backend = m.backend || tier.backend || 'agy';
  const model = m.model || (backend === tier.backend && tier.model);
  return `<section class="role" data-role="${esc(m.id || m.agent_id)}">
    <strong>${icon('agent')} @${esc(m.id || m.agent_id)}</strong>
    ${field('persona_id','Персона',persona,state.catalog.personas.map(p=>p.id))}
    ${field('backend','Провайдер',backend,['agy','codex',...getAllAvailableModels().map(m=>m.backend)],providerNames)}
    ${models(backend,model)}
    ${field('effort','Усилие',m.effort || tier.effort || 'medium',Object.keys(effortNames),effortNames)}
    ${field('autonomy','Доступ',m.autonomy || team?.defaults?.autonomy || 'workspace-auto',Object.keys(accessNames),accessNames)}
  </section>`;
}

export function builder(team) {
  if (!team) return '';
  return `<div class="row"><strong>Роли · ${team.members.length}</strong>
    <button type="button" class="btn btn-sm" data-action="grant-all">${icon('lockOpen')} Полный доступ всем</button></div>
    <div class="roles">${team.members.map(m => roleCard(m,team)).join('')}</div>`;
}

export function overrides(root) {
  return Object.fromEntries([...root.querySelectorAll('[data-role]')].map(card =>
    [card.dataset.role,Object.fromEntries([...card.querySelectorAll('[data-field]')].map(el => [el.dataset.field,el.value]))]));
}

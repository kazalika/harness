import {api, toast} from '../api.js';
import {escapeHTML as esc} from '../markdown.js';

const number = n => Number(n || 0).toLocaleString('ru-RU', {maximumFractionDigits: 1});
const pct = n => n == null ? '—' : number(n) + '%';
const seconds = ms => ms ? number(ms / 1000) + ' с' : '—';
const periods = {'7d':'7д', '30d':'30д', '90d':'90д', '365d':'Год', all:'Всё'};
const groups = {by_model:'Модели', by_backend:'Провайдеры', by_team:'Команды', by_role:'Роли'};
const colors = ['blue','ok','amber','ink'];
const labels = ['Новые вх.', 'Кэш', 'Мысли', 'Выход'];
let range = '30d', tab = 'stats', group = 'by_model';

function controls(key, options, active) {
  return `<div class="switch">${Object.entries(options).map(([id, label]) =>
    `<button data-${key}="${id}" aria-pressed="${id === active}">${label}</button>`).join('')}</div>`;
}

function chart(data) {
  const end = Date.parse(data.generated_at.slice(0,10));
  const day = 86400000;
  const start = range === 'all' ? Date.parse(data.daily[0]?.date) || end : end - (parseInt(range,10)-1)*day;
  const width = 900 / (1 + (end-start)/day);
  const peak = Math.max(1,...data.daily.map(d=>d.total_tokens));
  const tokens = d => [d.new_input_tokens, d.cached_tokens, d.thought_tokens,
    Math.max(0, d.total_tokens - d.input_tokens - d.thought_tokens)];
  const totals = tokens(data.totals);
  const bars = data.daily.map(d => {
    const x = (Date.parse(d.date)-start)/day*width;
    const values = tokens(d);
    let y = 140;
    const segments = values.map((n,i) => {
      const height = n*140/peak;
      y -= height;
      return `<rect x="${x+width*.1}" y="${y}" width="${width*.8}" height="${height}" fill="var(--${colors[i]})"/>`;
    });
    return `<g><title>${esc(d.date)} · ${number(d.total_tokens)} токенов
${values.map((n,i)=>labels[i]+' '+number(n)).join(' · ')}</title>${segments.join('')}</g>`;
  });
  const date = t => new Date(t).toLocaleDateString('ru-RU',{timeZone:'UTC'});
  return `<section class="analytics-chart">
    <div class="analytics-row"><h3>Токены по дням</h3><span>Пик ${number(peak)}</span></div>
    ${data.totals.total_tokens ? `<svg viewBox="0 0 900 140" preserveAspectRatio="none" role="img" aria-label="Расход токенов по дням">
      <path d="M0 0H900 M0 35H900 M0 70H900 M0 105H900 M0 140H900" stroke="var(--rule-2)" stroke-dasharray="4 3"/>
      ${bars.join('')}</svg>
      <div class="analytics-row"><span>${date(start)}</span><span>UTC</span><span>${date(end)}</span></div>` :
      '<p>Нет данных о расходе токенов за этот период.</p>'}
    <div class="analytics-legend">${labels.map((name,i)=>`<span><i class="series-${i}"></i>${name} <b>${number(totals[i])}</b></span>`).join('')}</div>
  </section>`;
}

function quotas(history) {
  if (!history.length) return '<p>История квот появится после первого успешного обновления.</p>';
  return `<div class="analytics-quotas">${history.map(q=>{
    const first = Date.parse(q.points[0].ts), last = q.points.at(-1);
    const span = Date.parse(last.ts)-first;
    const points = q.points.map(p=>`${span ? (Date.parse(p.ts)-first)*200/span : 200},${40-p.remaining_pct*.4}`);
    return `<section><div class="analytics-row"><span>${esc(q.backend)} / ${esc(q.bucket_id)}</span><b>${pct(last.remaining_pct)}</b></div>
      <svg viewBox="-2 -2 204 44" role="img" aria-label="История остатка квоты" preserveAspectRatio="none">
        <title>${esc(last.ts)} · ${pct(last.remaining_pct)}</title>
        <path d="M0 0H200 M0 20H200 M0 40H200" stroke="var(--rule-2)"/>
        <polyline points="${points.join(' ')}" fill="none" stroke="var(--blue)" stroke-width="1.5"/>
        <circle cx="200" cy="${40-last.remaining_pct*.4}" r="2" fill="var(--blue)"/>
      </svg></section>`;
  }).join('')}</div>`;
}

function breakdown(root,data) {
  let sort = 'total_tokens', direction = -1;
  const columns = {name:'Группа',turns:'Ходы',new_input_tokens:'Новые вх.',cached_tokens:'Кэш',thought_tokens:'Мысли',
    output_tokens:'Выход¹',total_tokens:'Всего',errors:'Ошибки',cancels:'Отмены'};
  function draw() {
    const rows = [...data[group]].sort((a,b)=>direction*(sort==='name' ? a.name.localeCompare(b.name) : a[sort]-b[sort]));
    root.innerHTML = controls('group',groups,group) + (rows.length ? `<div class="analytics-scroll"><table>
      <thead><tr>${Object.entries(columns).map(([id,name])=>`<th><button data-sort="${id}">${name}${sort===id ? direction>0?' ↑':' ↓':''}</button></th>`).join('')}</tr></thead>
      <tbody>${rows.map(r=>`<tr><td>${esc(r.name)} ${r.backend?`<small>${esc(r.backend)}</small>`:''}</td>
        ${Object.keys(columns).slice(1).map(k=>`<td>${number(r[k])}</td>`).join('')}</tr>`).join('')}</tbody></table></div>
      <small>¹ В таблице указан выход провайдера. На графике мысли выделены отдельно.</small>` : '<p>Нет ходов для этой группы.</p>');
  }
  root.addEventListener('click',e=>{
    const key = e.target.dataset.sort;
    if (key) {
      direction = sort===key ? -direction : key==='name'?1:-1;
      sort = key;
    } else if (e.target.dataset.group) group = e.target.dataset.group;
    else return;
    draw();
  });
  draw();
}

function statistics(root,data) {
  const totals = {total_tokens:'Токены',turns:'Ходы',chats:'Чаты',runs:'Запуски',errors:'Ошибки',cancels:'Отмены'};
  root.innerHTML = `<div class="analytics-kpi">${Object.entries(totals).map(([id,label])=>
    `<div><small>${label}</small><strong>${number(data.totals[id])}</strong></div>`).join('')}</div>
    ${chart(data)}<div class="analytics-groups"></div><h3>Остаток квот</h3>${quotas(data.quota_history)}`;
  breakdown(root.querySelector('.analytics-groups'),data);
}

function modelCard(m) {
  const n = m.note;
  const fields = {strengths:'Сильные стороны',caveats:'Ограничения',quota_tips:'Советы по квоте'};
  const metrics = {'Ходы':number(m.turns),'p50 / p95':seconds(m.p50_duration_ms)+' / '+seconds(m.p95_duration_ms),
    'Токены / ход':number(m.avg_tokens_per_turn),'Кэш':pct(m.cache_hit_pct),'Ошибки':pct(m.error_rate_pct),'Отмены':pct(m.cancel_rate_pct)};
  return `<article class="analytics-model">
    <div class="analytics-row"><h3>${esc(m.display_name || m.model_id)}</h3>
    <span>${esc(m.backend)} / ${esc(m.quota_group || '—')} · ${pct(m.remaining_pct)}</span></div>
    <small>${esc(m.model_id)} · Усилия ${esc(m.allowed_efforts?.join(', ') || '—')}</small>
    <dl>${Object.entries(metrics).map(([k,v])=>`<div><dt>${k}</dt><dd>${!m.turns && k!=='Ходы'?'—':v}</dd></div>`).join('')}</dl>
    <div class="analytics-tags">${m.low_sample?'<span class="sample">Мало данных (n &lt; 10)</span>':''}
      ${(n.role_tags||[]).map(t=>`<span>${esc(t)}</span>`).join('')}</div>
    ${Object.entries(fields).map(([k,label])=>n[k]?`<p><b>${label}</b> · ${esc(n[k])}</p>`:'').join('')}
    <details><summary>${n.model_id?'Изменить':'Добавить'} заметку</summary>
      <form><label>Роли через запятую<input type="text" name="role_tags" placeholder="architect, coder, reviewer, fast, ui" value="${esc(n.role_tags?.join(', '))}"></label>
      ${Object.entries(fields).map(([k,label])=>`<label>${label}<textarea rows="2" name="${k}">${esc(n[k])}</textarea></label>`).join('')}
      <button class="btn btn-primary" type="submit">Сохранить</button></form>
    </details></article>`;
}

function models(root,data) {
  root.innerHTML = `<input type="text" class="analytics-filter" aria-label="Поиск моделей" placeholder="Модель, провайдер или тег роли">
    <div class="analytics-models">${data.models.map(modelCard).join('')}</div><p>Нет подходящих моделей.</p>`;
  const input = root.querySelector('input');
  const list = root.querySelector('.analytics-models');
  function filter() {
    const query = input.value.trim().toLowerCase();
    let found = false;
    data.models.forEach((m,i)=>{
      const match = [m.backend,m.model_id,m.display_name,...(m.note.role_tags||[])].join(' ').toLowerCase().includes(query);
      list.children[i].hidden = !match;
      found ||= match;
    });
    list.nextElementSibling.hidden = found;
  }
  input.addEventListener('input',filter);
  filter();
  list.addEventListener('submit',async e=>{
    e.preventDefault();
    const form = e.target;
    const card = form.closest('article');
    const m = data.models[[...list.children].indexOf(card)];
    const body = {...Object.fromEntries(new FormData(form)),backend:m.backend,model_id:m.model_id};
    body.role_tags = body.role_tags.split(/[,\s]+/).filter(Boolean);
    const button = form.querySelector('button');
    button.disabled = true;
    try {
      m.note = await api('/api/models/notes',{method:'PUT',body});
      card.outerHTML = modelCard(m);
      filter();
      toast('Заметка сохранена');
    } catch(err) {
      toast(err.message);
      button.disabled = false;
    }
  });
}

export function renderInsights(stage) {
  stage.innerHTML = '<section class="analytics"></section>';
  const root = stage.firstElementChild;
  let pending;
  async function load() {
    pending?.abort();
    pending = new AbortController();
    const {signal} = pending;
    root.innerHTML = `<div class="analytics-row analytics-head">
      ${controls('insight',{stats:'Статистика',models:'Модели и заметки'},tab)}
      ${controls('range',periods,range)}
      <button class="btn" data-reload>Обновить</button>
      </div><div class="analytics-body">Загрузка…</div>`;
    const body = root.lastElementChild;
    try {
      const path = tab==='stats'?'stats':'models/insights';
      const data = await api(`/api/${path}?range=${range}`,{signal});
      if (body.isConnected && !signal.aborted) (tab==='stats'?statistics:models)(body,data);
    } catch(err) {
      if (!signal.aborted) body.textContent = err.message;
    }
  }
  root.addEventListener('click',e=>{
    const button = e.target.closest('[data-insight],[data-range],[data-reload]');
    if (!button) return;
    tab = button.dataset.insight || tab;
    range = button.dataset.range || range;
    load();
  });
  load();
}

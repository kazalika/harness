import { escapeHTML as esc } from '../markdown.js';
import { stored, remember } from './appearance.js';

function meter(n, short) {
  return `<svg class="meter" viewBox="0 0 100 10" preserveAspectRatio="none" aria-hidden="true">
    <rect width="100" height="10" fill="var(--track)"/>
    <rect width="${n ?? 0}" height="${short == null ? 10 : 5}" fill="currentColor"/>
    ${short == null ? '' : `<rect y="7" width="${short}" height="3" fill="currentColor"/>`}</svg>`;
}
function countdown() {
  for (const t of document.querySelectorAll('#pop:not([hidden]) time')) {
    const s = Math.max(0, Math.ceil((Number(t.dataset.reset) - Date.now()) / 1000));
    const hours = Math.floor(s / 3600);
    t.textContent = hours >= 24
      ? `${Math.floor(hours / 24)}д ${String(hours % 24).padStart(2, '0')}ч`
      : [hours, Math.floor(s / 60) % 60, s % 60].map((n) => String(n).padStart(2, '0')).join(':');
  }
}
setInterval(countdown, 1000);
document.querySelector('.quotas').addEventListener('click', () => queueMicrotask(countdown));

export function renderQuotas(system) {
  const { agy, codex } = system?.quotas || {};
  const groups = agy?.groups || [];
  const plan = codex?.groups?.find((g) => g.description)?.description.replace(/^Plan:\s*/i, '');
  const rows = [
    ['GEM', 'Antigravity · Gemini', groups.filter((g) => /gemini/i.test(g.name))],
    ['CLD', 'Antigravity · Claude/GPT', groups.filter((g) => /claude|gpt/i.test(g.name))],
    ['CDX', 'OpenAI Codex', codex?.groups || []],
  ];
  let gauges = '',
    body = '',
    history = {};
  try {
    history = JSON.parse(stored('quota.hist')) || {};
  } catch {}
  if (typeof history !== 'object' || Array.isArray(history)) history = {};
  for (const [code, label, list] of rows) {
    const buckets = list.flatMap((g) => g.buckets || []).filter((b) => Number.isFinite(b.remaining_pct));
    const bucket = (w) =>
      buckets.filter((b) => b.window === w).sort((a, b) => a.remaining_pct - b.remaining_pct)[0];
    const pct = (b) => b && Math.max(0, Math.min(100, Math.round(b.remaining_pct)));
    const week = pct(bucket('weekly')),
      short = pct(bucket('5h'));
    const windows = [...new Set(buckets.map(b => b.window))].sort((a,b) =>
      Number(b === 'weekly') - Number(a === 'weekly'));
    const windowLabel = w => w === 'weekly' ? '7д' : w === '5h' ? '5ч' : esc(w);
    const primary = week ?? short ?? pct(bucket(windows[0]));
    const level = Math.min(primary ?? 100, short ?? 100);
    const show = (n) => (n == null ? '—' : n + '%');
    const details = windows.map(w => windowLabel(w) + ' ' + show(pct(bucket(w)))).join(' · ');
    gauges += `<span class="${level < 15 ? 'low' : level < 35 ? 'warn' : ''}" title="${label} · ${details || 'Нет данных'}"><b>${code}</b>${meter(primary, week == null ? null : short)}<span>${show(primary)}</span></span>`;
    let points = Array.isArray(history[code]) ? history[code].filter(Number.isFinite).slice(-11) : [];
    if (week != null && points.at(-1) !== week) points.push(week);
    history[code] = points;
    const spark =
      points.length > 1
        ? `<svg width="72" height="22" aria-label="История остатка"><polyline fill="none" stroke="currentColor" points="${points.map((v, i) => i * 6 + ',' + (21 - v * 0.2)).join(' ')}"/></svg>`
        : '';
    body += `<section><div class="row"><strong>${label}</strong><small>${code === 'CDX' ? esc(plan) : ''}</small>${spark}</div>
      ${!windows.length ? '<small class="quota-idle">Нет данных</small>' : windows
        .map((w) => {
          const b = bucket(w),
            n = pct(b),
            reset = Date.parse(b?.reset_time);
          return `<div class="bucket"><span>${windowLabel(w)}</span>${meter(n)}<b>${show(n)}</b>
        ${reset > 0 ? `<time title="До сброса" data-reset="${reset}"></time>`
          : b.remaining_pct >= 100
            ? '<small class="quota-idle" title="Окно лимита ещё не запущено расходом">не начато</small>'
            : '<small class="quota-idle">—</small>'}</div>`;
        })
        .join('')}</section>`;
  }
  remember('quota.hist', JSON.stringify(history));
  document.querySelector('.quotas').innerHTML = gauges + ' ▾';
  document.querySelector('#quota-buckets').innerHTML = body;
  countdown();
}

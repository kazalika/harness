const html = document.documentElement;
const panel = document.querySelector('#appearance');
const sidebar = document.querySelector('#sidebar');
const groups = [
  ['theme', 'Тема', { light: 'Светлая', dark: 'Тёмная' }],
  ['font', 'Шрифтовой профиль', { blueprint: 'Чертёж', terminal: 'Терминал', spec: 'Техпаспорт' }],
  ['size', 'Базовый кегль', [13, 14, 15, 16].reduce((o, n) => ({ ...o, [n]: n }), {})],
  ['density', 'Плотность контролов', { compact: 'Compact', balanced: 'Balanced', spacious: 'Spacious' }],
];

export function remember(key, value) {
  try {
    localStorage.setItem('harness.' + key, value);
  } catch {}
}
export function stored(key) {
  try {
    return localStorage.getItem('harness.' + key);
  } catch {
    return null;
  }
}

function update(key, value) {
  if (key === 'size') html.style.setProperty('--base', value + 'px');
  else if (key) html.dataset[key] = value;
  const { theme, font, density } = html.dataset;
  const size = parseInt(html.style.getPropertyValue('--base'));
  if (key) {
    remember('theme', theme);
    remember('typo', JSON.stringify({ font, density, size }));
  }
  document.querySelector('[data-action=theme]').setAttribute('aria-pressed', theme === 'dark');
  for (const el of panel.querySelectorAll('[data-pref]')) {
    el.setAttribute(
      'aria-pressed',
      el.dataset.value === String(el.dataset.pref === 'size' ? size : html.dataset[el.dataset.pref]),
    );
  }
  panel.querySelector('output').textContent = font + ' · ' + size + ' px · ' + density;
}
panel.innerHTML = `<div class="row"><strong>Типографика и масштаб</strong><button data-action="appearance" aria-label="Закрыть">×</button></div>
  ${groups
    .map(
      ([key, label, options]) =>
        `<h4>${label}</h4><div class="switch">${Object.entries(options)
          .map(
            ([value, text]) =>
              `<button data-action="pref" data-pref="${key}" data-value="${value}">${text}</button>`,
          )
          .join('')}</div>`,
    )
    .join('')}
  <h4>Образец</h4><h2>Графы команд</h2><p>Сравнить способы навигации.</p>
  <output></output><p><button data-action="defaults">Сбросить</button></p>`;
update();
sidebar.classList.toggle('collapsed', stored('ledger.folded') === 'true');
const pop = document.querySelector('#pop');
function quotas(open) {
  pop.hidden = !open;
  document.querySelector('.quotas').setAttribute('aria-expanded', open);
}
function theme() {
  update('theme', html.dataset.theme === 'dark' ? 'light' : 'dark');
}
document.addEventListener('click', (e) => {
  const button = e.target.closest('[data-action]');
  const action = button?.dataset.action;
  if (!panel.contains(e.target) && action !== 'appearance') panel.hidden = true;
  if (!pop.contains(e.target) && action !== 'quotas') quotas(false);
  switch (action) {
    case 'quotas':
      quotas(pop.hidden);
      break;
    case 'refresh-quota':
      quotas(true);
      break;
    case 'theme':
      theme();
      break;
    case 'appearance':
      panel.hidden = !panel.hidden;
      break;
    case 'pref':
      update(button.dataset.pref, button.dataset.value);
      break;
    case 'defaults':
      update('font', 'terminal');
      update('size', 14);
      update('density', 'balanced');
      break;
    case 'collapse':
      remember('ledger.folded', sidebar.classList.toggle('collapsed'));
      break;
  }
});
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && (!panel.hidden || !pop.hidden)) {
    e.preventDefault();
    panel.hidden = true;
    quotas(false);
  }
  if (
    e.shiftKey &&
    !e.ctrlKey &&
    !e.metaKey &&
    !e.altKey &&
    e.code === 'KeyD' &&
    !e.repeat &&
    !e.target.closest('input,textarea,[contenteditable]')
  )
    theme();
});

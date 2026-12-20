import { api, state } from '../api.js';
import { escapeHTML as esc } from '../markdown.js';
import { splitter } from './panels.js';

const panel = document.querySelector('#peek');
const plurals = new Intl.PluralRules('ru');
const lineUnits = { one: 'строка', few: 'строки', many: 'строк' };
let generation = 0;
export function closePeek() {
  generation++;
  panel.hidden = true;
  panel.replaceChildren();
}
async function peek(button) {
  const version = ++generation;
  const { path } = button.dataset;
  const start = Number(button.dataset.start) || 1;
  const end = Number(button.dataset.end) || start;
  const scope = state.tab === 'runs' ? { run_id: state.activeRunId } : { chat_id: state.activeChatId };
  panel.hidden = false;
  panel.innerHTML =
    splitter('peek') +
    `<div class="row peek-head"><strong></strong><button data-action="close-peek" aria-label="Закрыть">×</button></div><section>Чтение…</section>`;
  const title = panel.querySelector('strong');
  title.textContent = path.split('/').pop();
  const body = panel.querySelector('section');
  try {
    const source = await api('/api/files/peek?' + new URLSearchParams({ ...scope, path }));
    if (version !== generation) return;
    const lines = source.content.split('\n');
    if (lines.at(-1) === '') lines.pop();
    const range = end > start ? `:${start}–${end}` : `:${start}`;
    title.textContent = source.path + (button.dataset.start ? range : '');
    title.title = source.abs_path;
    const count = Number(source.total_lines);
    const size = (Number(source.size) / 1024).toFixed(1);
    body.innerHTML = `<div class="peek-bar">
        <button class="btn btn-xs" data-action="copy-path">Копировать путь</button>
        <button class="btn btn-xs" data-action="copy-command">Копировать code -g</button>
        <span class="peek-meta">${source.truncated ? 'Показано ' : ''}${count} ${lineUnits[plurals.select(count)]} · ${size} КБ</span>
      </div>
      ${source.truncated ? '<small>Показано начало файла · лимит 256 КБ</small>' : ''}
      ${start > lines.length ? '<small>Строка за пределами фрагмента</small>' : ''}
      <pre>${lines.map((line, i) => `<span class="${i + 1 >= start && i + 1 <= end ? 'highlight' : ''}"><i aria-hidden="true" data-line="${i + 1}"></i>${esc(line)}\n</span>`).join('')}</pre>`;
    body.querySelector('pre').style.setProperty('--digits', String(lines.length).length);
    body.querySelector('[data-action=copy-path]').dataset.copy = source.abs_path;
    body.querySelector('[data-action=copy-command]').dataset.copy =
      "code -g '" + source.abs_path.replaceAll("'", "'\\''") + ':' + start + "'";
    body.querySelector('.highlight')?.scrollIntoView({ block: 'center' });
  } catch (err) {
    body.textContent = 'Не удалось прочитать файл · ' + err.message;
  }
}
document.addEventListener('click', async (e) => {
  const button = e.target.closest('[data-action]');
  if (!button) return;
  if (button.dataset.action === 'peek') peek(button);
  if (button.dataset.action === 'close-peek') closePeek();
  if (button.dataset.copy) {
    try {
      await navigator.clipboard.writeText(button.dataset.copy);
      button.textContent = '✓ Скопировано';
    } catch {
      button.textContent = 'Нет доступа к буферу';
    }
  }
});
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && !e.defaultPrevented && !panel.hidden && !document.querySelector('dialog[open]')) {
    e.preventDefault();
    closePeek();
  }
});

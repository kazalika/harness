import { escapeHTML as esc } from '../markdown.js';

// Reuse the escaped option lists from the catalog. Keep only the hidden
// input in the form so FormData and change events share one source of truth.
export function picker(attrs, html, label) {
  const options = document.createElement('template');
  options.innerHTML = html;
  const choice =
    options.content.querySelector('[selected]') || options.content.querySelector('option');
  return `<span class="picker"><input type="hidden" ${attrs} value="${esc(choice?.value)}">
    <button type="button" class="pick" aria-haspopup="listbox" aria-expanded="false" data-action="pick" aria-label="${esc(label)}" title="${esc(label)}"><span>${esc(choice?.textContent)}</span> ▾</button>
    <template>${html}</template></span>`;
}

export function setPickerValue(input, value) {
  const button = input.nextElementSibling;
  const options = button.nextElementSibling.content.querySelectorAll('option');
  const selected = Array.from(options).find((o) => o.value === value);
  if (!selected) return;
  input.value = value;
  button.firstElementChild.textContent = selected.textContent;
}

export function replaceOptions(input, html) {
  const template = input.nextElementSibling.nextElementSibling;
  template.innerHTML = html;
  setPickerValue(
    input,
    (template.content.querySelector('[selected]') || template.content.querySelector('option'))?.value,
  );
}

const menu = document.createElement('div');
menu.setAttribute('role', 'listbox');
menu.id = 'picker-menu';
let trigger, triggerTop;
function close(focus = false) {
  if (!trigger) return;
  trigger.setAttribute('aria-expanded', 'false');
  if (focus) trigger.focus({ preventScroll: true });
  trigger = null;
  menu.remove();
}

function open(button) {
  if (button === trigger) return close(true);
  close();
  trigger = button;
  button.setAttribute('aria-expanded', 'true');
  button.setAttribute('aria-controls', menu.id);
  const input = button.previousElementSibling;
  menu.setAttribute('aria-label', button.title);
  menu.replaceChildren(
    ...Array.from(button.nextElementSibling.content.querySelectorAll('option'), (option) => {
      const item = document.createElement('button');
      item.type = 'button';
      item.setAttribute('role', 'option');
      item.setAttribute('aria-selected', option.value === input.value);
      item.textContent = option.textContent;
      item.dataset.value = option.value;
      item.disabled = option.disabled;
      item.tabIndex = -1;
      return item;
    }),
  );
  document.body.append(menu);
  const r = button.getBoundingClientRect();
  triggerTop = r.top;
  menu.style.minWidth = Math.min(r.width, innerWidth - 16) + 'px';
  menu.style.left = Math.max(8, Math.min(r.left, innerWidth - menu.offsetWidth - 8)) + 'px';
  menu.style.top =
    (r.bottom + menu.offsetHeight + 8 > innerHeight
      ? Math.max(8, r.top - menu.offsetHeight - 4)
      : r.bottom + 4) + 'px';
  const active = menu.querySelector('[aria-selected=true]:enabled') || menu.querySelector(':enabled');
  active?.focus({ preventScroll: true });
  active?.scrollIntoView({ block: 'nearest' });
}

document.addEventListener('click', (e) => {
  const button = e.target.closest('[data-action=pick]');
  if (button) return open(button);
  const item = e.target.closest('#picker-menu [role=option]');
  if (trigger && item) {
    const input = trigger.previousElementSibling;
    close(true);
    setPickerValue(input, item.dataset.value);
    input.dispatchEvent(new Event('change', { bubbles: true }));
  } else close();
});
document.addEventListener('keydown', (e) => {
  if (!trigger) {
    if (e.target.matches('.pick') && ['ArrowDown', 'ArrowUp'].includes(e.key)) {
      e.preventDefault();
      open(e.target);
    }
    return;
  }
  if (e.key === 'Escape') {
    e.preventDefault();
    return close(true);
  }
  if (e.key === 'Tab') return close(true);
  const items = [...menu.querySelectorAll('button:enabled')];
  const i = items.indexOf(document.activeElement);
  const next = { ArrowDown: i + 1, ArrowUp: i - 1, Home: 0, End: items.length - 1 }[e.key];
  if (next == null) return;
  e.preventDefault();
  items[(next + items.length) % items.length]?.focus();
});
window.addEventListener('resize', () => close());
document.addEventListener(
  'scroll',
  (e) => {
    if (trigger && !menu.contains(e.target) && trigger.getBoundingClientRect().top !== triggerTop) close();
  },
  true,
);

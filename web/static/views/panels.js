import { stored, remember } from './appearance.js';

const root = document.documentElement;
export function splitter(key) {
  return `<div role="separator" tabindex="0" aria-orientation="vertical" aria-label="Изменить ширину" title="Двойной щелчок — сбросить ширину" data-resize="${key}"></div>`;
}
function setWidth(key, width) {
  if (width) root.style.setProperty('--w-' + key, width + 'px');
  else root.style.removeProperty('--w-' + key);
}
for (const key of ['art', 'side', 'peek']) setWidth(key, Number(stored('w.' + key)));

function dimensions(handle) {
  const key = handle.dataset.resize;
  const host = key === 'peek' ? handle.parentElement : handle.closest('.run-cockpit');
  const total = key === 'peek' ? innerWidth : host.clientWidth;
  const width =
    key === 'peek'
      ? host.clientWidth
      : host.querySelector(key === 'art' ? '.artifacts-pane' : '.feed-pane').clientWidth;
  return {
    key,
    width,
    sign: key === 'art' ? 1 : -1,
    min: key === 'art' ? 320 : 300,
    max: total - (key === 'peek' ? 100 : 320),
  };
}
function resize(info, delta, save) {
  const width = Math.round(Math.min(info.max, Math.max(info.min, info.width + info.sign * delta)));
  setWidth(info.key, width);
  if (save) remember('w.' + info.key, width);
}
document.addEventListener('pointerdown', (e) => {
  const handle = e.target.closest('[data-resize]');
  if (!handle || e.button !== 0 || !e.isPrimary || root.classList.contains('resizing')) return;
  const info = dimensions(handle);
  handle.setPointerCapture(e.pointerId);
  root.classList.add('resizing');
  const move = (ev) => {
    if (ev.pointerId === e.pointerId) resize(info, ev.clientX - e.clientX, false);
  };
  function finish(ev) {
    if (ev.pointerId !== e.pointerId) return;
    root.classList.remove('resizing');
    handle.removeEventListener('pointermove', move);
    document.removeEventListener('lostpointercapture', finish);
    if (handle.isConnected && ev.clientX !== e.clientX) resize(info, ev.clientX - e.clientX, true);
  }
  handle.addEventListener('pointermove', move);
  // A live SSE update may replace the handle during a drag. In that case
  // lostpointercapture is delivered to the document.
  document.addEventListener('lostpointercapture', finish);
});
document.addEventListener('dblclick', (e) => {
  const key = e.target.dataset.resize;
  if (key) {
    setWidth(key, 0);
    remember('w.' + key, '');
  }
});
document.addEventListener('keydown', (e) => {
  if (e.target.dataset.resize && ['ArrowLeft', 'ArrowRight'].includes(e.key)) {
    e.preventDefault();
    resize(dimensions(e.target), e.key === 'ArrowLeft' ? -20 : 20, true);
  }
});

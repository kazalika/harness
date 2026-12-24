// One visible feed at a time. Preserve the reader's position across snapshot refreshes.
let current;
let scrollLocked = false;
let frame = 0;
let lastPaint = 0;

function updateScroll() {
  if (!current) return;
  const distance = Math.max(0, current.scrollHeight - current.scrollTop - current.clientHeight);
  scrollLocked = distance > 32;
  const jump = current.nextElementSibling;
  const jumpThreshold = Math.max(240, Math.round(current.clientHeight * 0.5));
  jump.hidden = distance < jumpThreshold;
  if (!jump.hidden) {
    const label = current.querySelector('.badge-thinking') ? '↓ Идёт ответ · К концу' : '↓ К концу';
    if (jump.firstElementChild.textContent !== label) jump.firstElementChild.textContent = label;
  }
}

export function follow() {
  if (!current) return;
  scrollLocked = false;
  current.scrollTop = current.scrollHeight;
  current.nextElementSibling.hidden = true;
}

export function isFollowing(el) {
  if (el === current) updateScroll();
  return !scrollLocked;
}

const resize = new ResizeObserver(()=>{
  if (scrollLocked) updateScroll();
  else follow();
});

export function attachFeed(feed,scope,position) {
  resize.disconnect();
  current?.removeEventListener('scroll',updateScroll);
  cancelAnimationFrame(frame);
  frame = 0;
  current = feed;
  if (!feed) return;
  feed.dataset.feedScope = scope;
  if (!feed.nextElementSibling?.matches('.jump-end')) {
    feed.insertAdjacentHTML('afterend','<div class="jump-end" hidden><button class="btn btn-sm" data-action="follow">↓ К концу</button></div>');
  }
  if (position == null) follow();
  else {
    feed.scrollTop = position;
    updateScroll();
  }
  feed.addEventListener('scroll',updateScroll);
  resize.observe(feed);
}

export function scheduleFeed(update) {
  if (frame || !current) return;
  function paint(now) {
    if (now-lastPaint < 32) { frame = requestAnimationFrame(paint); return; }
    frame = 0;
    lastPaint = now;
    const pinned = isFollowing(current);
    update(current);
    if (pinned) follow();
    else updateScroll();
  }
  frame = requestAnimationFrame(paint);
}

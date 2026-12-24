// One visible feed at a time. Preserve the reader's position across snapshot refreshes.
let current;
let scrollLocked = false;
let lastTop = 0;
let frame = 0;
let lastPaint = 0;

function updateScroll() {
  if (!current) return;
  const distance = Math.max(0, current.scrollHeight - current.scrollTop - current.clientHeight);
  // Growth changes the distance without moving the reader.
  if (distance <= 32) scrollLocked = false;
  else if (current.scrollTop < lastTop) scrollLocked = true;
  lastTop = current.scrollTop;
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
  lastTop = current.scrollTop;
  current.nextElementSibling.hidden = true;
}

// A prepend is an explicit request to read history, even on a short feed.
export function restoreHistoryPosition(feed, top) {
  feed.scrollTop = top;
  if (current !== feed) return;
  scrollLocked = true;
  lastTop = feed.scrollTop;
}

export function isFollowing(el) {
  if (el === current) updateScroll();
  return !scrollLocked;
}

export function keepFollowing() {
  updateScroll();
  if (!scrollLocked) follow();
}

// Observe message sizes too. The viewport can stay fixed as diagrams,
// fonts and artifact labels finish rendering inside a message.
const resize = new ResizeObserver(keepFollowing);
const children = new MutationObserver(records => {
  for (const {removedNodes, addedNodes} of records) {
    for (const node of removedNodes) if (node instanceof Element) resize.unobserve(node);
    for (const node of addedNodes) if (node instanceof Element) resize.observe(node);
  }
  keepFollowing();
});

export function attachFeed(feed,scope,position) {
  children.disconnect();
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
    scrollLocked = true;
    feed.scrollTop = position;
    updateScroll();
  }
  feed.addEventListener('scroll',updateScroll);
  resize.observe(feed);
  for (const item of feed.children) resize.observe(item);
  children.observe(feed, {childList:true});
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

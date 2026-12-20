// One visible feed at a time. Preserve the reader's position across snapshot refreshes.
let current;
let scrollLocked = false;
let lastTop = 0;
let frame = 0;
let lastPaint = 0;

function lock(value) {
  scrollLocked = value;
  if (!current) return;
  const jump = current.nextElementSibling;
  jump.hidden = !value;
  if (value) jump.firstElementChild.textContent = current.querySelector('.badge-thinking') ?
    '↓ Идёт ответ · К концу' : '↓ К концу';
}

export function follow() {
  if (!current) return;
  lock(false);
  current.scrollTop = current.scrollHeight;
  lastTop = current.scrollTop;
}

export function isFollowing(el) {
  if (el && el.scrollHeight-el.scrollTop-el.clientHeight > 48) lock(true);
  return !scrollLocked;
}

const resize = new ResizeObserver(()=>{
  if (!scrollLocked) follow();
});

export function attachFeed(feed,scope,position) {
  resize.disconnect();
  cancelAnimationFrame(frame);
  frame = 0;
  current = feed;
  if (!feed) return;
  feed.dataset.feedScope = scope;
  feed.insertAdjacentHTML('afterend','<div class="jump-end" hidden><button class="btn btn-sm" data-action="follow">↓ К концу</button></div>');
  if (position == null) follow();
  else {
    lock(true);
    feed.scrollTop = position;
    lastTop = feed.scrollTop;
  }
  let touchY;
  feed.addEventListener('wheel',e=>{ if (e.deltaY < 0) lock(true); },{passive:true});
  feed.addEventListener('touchstart',e=>{ touchY = e.touches[0].clientY; },{passive:true});
  feed.addEventListener('touchmove',e=>{
    const y = e.touches[0].clientY;
    if (y > touchY) lock(true);
    touchY = y;
  },{passive:true});
  feed.addEventListener('scroll',()=>{
    if (feed !== current) return;
    if (feed.scrollTop < lastTop) lock(true);
    else if (feed.scrollTop > lastTop && feed.scrollHeight-feed.scrollTop-feed.clientHeight <= 48) lock(false);
    lastTop = feed.scrollTop;
  });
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
  }
  frame = requestAnimationFrame(paint);
}

const prefix = 'harness.draft.';
const memory = new Map();

function read(key) {
  if (!memory.has(key)) {
    try { memory.set(key,JSON.parse(localStorage.getItem(prefix+key)) || {}); }
    catch { return {}; }
  }
  return memory.get(key);
}

export function hasDraft(kind,id) {
  return !!(read(kind+'.'+id).text?.trim() || (kind === 'run' && read('ask.'+id).text?.trim()));
}

function updateMarks() {
  for (const mark of document.querySelectorAll('.draft-mark')) {
    const entry = mark.closest('.entry');
    mark.hidden = !hasDraft(entry.dataset.action.slice(7),entry.dataset.id);
  }
}

function write(key,value) {
  memory.set(key,value || {});
  try {
    if (value) localStorage.setItem(prefix+key,JSON.stringify(value));
    else localStorage.removeItem(prefix+key);
  } catch { /* Private mode or storage quota. */ }
  updateMarks();
}

function resize(el) {
  if (el.tagName !== 'TEXTAREA') return;
  el.style.height = '';
  if (!el.value) return;
  const min = el.offsetHeight;
  el.style.height = 'auto';
  el.style.height = Math.max(min,Math.min(el.scrollHeight+2,160))+'px';
}

function save(el) {
  const key = el?.dataset.draft;
  if (!key) return;
  const target = el.id === 'run-msg-input' ? document.getElementById('run-msg-target')?.value : undefined;
  const value = {text:el.value,target,seq:el.dataset.seq};
  if (el.dataset.saved === JSON.stringify(value)) return;
  el.dataset.saved = JSON.stringify(value);
  write(key,value);
}

export function saveDrafts() {
  document.querySelectorAll('[data-draft]').forEach(save);
}

export function restoreDrafts(chatId,runId,root=document) {
  for (const el of root.querySelectorAll('[data-context-key]:not([data-draft])')) {
    el.dataset.draft = 'paths.' + el.dataset.contextKey;
    el.value = read(el.dataset.draft).text ?? el.value;
    el.dataset.saved = JSON.stringify({text:el.value});
  }
  const fields = {'chat-input':'chat.'+chatId,'run-msg-input':'run.'+runId,
    'chat-initial-prompt':'new_chat','run-goal':'new_run'};
  for (const el of root.querySelectorAll('#chat-input,#run-msg-input,#chat-initial-prompt,#run-goal,.ask-reply-input:not([data-draft])')) {
    const key = fields[el.id] || 'ask.'+runId;
    const draft = read(key);
    el.dataset.draft = key;
    if (draft.text && draft.seq === el.dataset.seq) el.value = draft.text;
    resize(el);
    el.dataset.saved = JSON.stringify({text:el.value,target:el.id === 'run-msg-input' ?
      document.getElementById('run-msg-target')?.value : undefined,seq:el.dataset.seq});
  }
}

export function draftTarget(id) {
  return read('run.'+id).target;
}

// Bind the acknowledgment to the submitted revision even if SSE replaced the form.
export function submitted(el) {
  save(el);
  const key = el.dataset.draft;
  const sent = read(key);
  return () => {
    if (read(key) !== sent) return;
    write(key,null);
    for (const field of document.querySelectorAll('[data-draft]')) {
      if (field.dataset.draft !== key || field.dataset.seq !== el.dataset.seq) continue;
      field.value = '';
      field.dataset.saved = JSON.stringify({...JSON.parse(field.dataset.saved),text:''});
      resize(field);
    }
  };
}

document.addEventListener('input',({target})=>{
  if (target.dataset.draft) { save(target); resize(target); }
});
document.addEventListener('change',({target})=>{
  if (target.id === 'run-msg-target') save(document.getElementById('run-msg-input'));
});
window.addEventListener('pagehide',saveDrafts);
window.addEventListener('storage',e=>{
  if (!e.key?.startsWith(prefix)) return;
  memory.delete(e.key.slice(prefix.length));
  updateMarks();
});

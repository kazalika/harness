import {hasDraft} from './drafts.js';
import { state, statusLabel, api } from '../api.js';
import { escapeHTML as esc } from '../markdown.js';
import { icon } from '../icons.js';

export function indicator(status = 'idle') {
  const glyph = status.startsWith('waiting') ? 'question'
    : status.startsWith('paused') || status === 'hibernated' ? 'pause'
    : status === 'completed' ? 'check'
    : ['failed','stopped'].includes(status) ? 'close' : '';
  const label = esc(statusLabel(status));
  return `<span class="indicator ${esc(status)}" role="img" aria-label="${label}" title="${label}">${glyph ? icon(glyph) : ''}</span>`;
}

const title = item => item.title || item.team_name || item.team_id || 'Новый чат';
const matches = (text, query) => text.toLowerCase().includes(query.trim().toLowerCase());

export function sessionCode(tab,id) {
  const index=state[tab].findIndex(item=>item.id===id);
  return (tab==='runs'?'R':'C')+'-'+String(index+1).padStart(2,'0');
}

export function sessions(header, list) {
  const tab = state.sidebarTab || 'runs';
  const kind = tab === 'runs' ? 'run' : 'chat';
  const active = tab === state.tab && (kind === 'run'
    ? !state.creatingRun && state.activeRunId : !state.creatingChat && state.activeChatId);
  const filter = header.querySelector('input');
  const query = filter?.dataset.tab === tab ? filter.value : '';
  const focused = filter && document.activeElement === filter;
  const searchLabel = tab === 'runs' ? 'Поиск запусков' : 'Поиск чатов';
  const creatingChat = state.tab === 'chats' && Boolean(state.creatingChat);
  const creatingRun = state.tab === 'runs' && Boolean(state.creatingRun);
  const sections = [
    { key: 'chats', label: 'Чаты', icon: 'chat', createAction: 'new-chat', createLabel: 'Новый чат', creating: creatingChat },
    { key: 'runs', label: 'Запуски', icon: 'nodes', createAction: 'new-run', createLabel: 'Новый запуск', creating: creatingRun },
  ];
  header.innerHTML = `
    <div class="ledger-nav" role="group" aria-label="Разделы ведомости">${sections.map(s => `
      <div class="ledger-row${tab === s.key ? ' is-active' : ''}${s.creating ? ' is-creating' : ''}">
        <button type="button" class="ledger-tab" data-action="sessions" data-sidebar-tab="${s.key}" aria-pressed="${tab === s.key}">
          ${icon(s.icon)}<span class="ledger-label">${s.label}</span><small class="ledger-count">${state[s.key].length}</small>
        </button>
        <button type="button" class="ledger-add" data-action="${s.createAction}" aria-label="${s.createLabel}" title="${s.createLabel}" aria-pressed="${s.creating}">
          ${icon('plus')}
        </button>
      </div>`).join('')}
    </div>
    <label class="search">${icon('search')}<input type="search" aria-label="${searchLabel}" data-tab="${tab}" placeholder="${searchLabel}…" value="${esc(query)}"></label>`;
  const input = header.querySelector('input');
  if (focused) {
    input.focus();
    input.setSelectionRange(filter.selectionStart, filter.selectionEnd);
  }
  function populate() {
    list.innerHTML = state[tab].map((item,i) => {
      if (!matches(title(item),input.value)) return '';
      const turns = Number(item.metrics?.total_turns ?? item.turn_count ?? 0);
      return `<div class="nav-item session ${item.id === active ? 'active' : ''}">
        <button class="entry" data-action="select-${kind}" data-id="${esc(item.id)}" title="${esc(title(item))}">
          <small>${kind==='run'?'R':'C'}-${String(i+1).padStart(2,'0')}</small>
          ${kind==='run'?indicator(item.status):item.id===state.activeChatId && state.chatGenerating?indicator('running'):''}
          <span class="nav-item-title"><span class="draft-mark" title="Есть черновик" ${hasDraft(kind,item.id)?"":"hidden"}>✎ </span>${esc(title(item))}</span>
        </button>
        <div class="session-meta">
          <small title="${turns} ходов">${turns}<span aria-hidden="true">⇄</span></small>
          <button class="nav-del-btn" data-action="delete-${kind}" data-id="${esc(item.id)}" title="Удалить">${icon('close')}</button>
        </div>
      </div>`;
    }).join('') || '<small class="empty-state">Ничего не найдено</small>';
  }
  input.addEventListener('input', () => { populate(); list.scrollTop = 0; });
  populate();
  if (filter?.dataset.tab !== tab) list.scrollTop = 0;
}

export function bindCommands({openRun, openChat, openFile}) {
  const dialog = document.querySelector('#command-bar');
  const input = dialog.querySelector('input');
  const results = dialog.querySelector('#commands');
  input.insertAdjacentHTML('beforebegin',icon('search'));
  let entries, visible, selected, generation = 0;

  function highlight(i) {
    if (!visible.length) return;
    results.children[selected]?.setAttribute('aria-selected','false');
    selected = (i + visible.length) % visible.length;
    const row = results.children[selected];
    row.setAttribute('aria-selected','true');
    row.scrollIntoView({block:'nearest'});
    input.setAttribute('aria-activedescendant',row.id);
  }
  function render(append = false) {
    visible = entries.filter(e => matches([e.label,e.hint,e.key].join(' '), input.value));
    const start = append ? results.querySelectorAll('[role=option]').length : 0;
    const html = visible.slice(start).map((e,index) => {
      const i = index + start;
      return `
      <div id="option-${i}" role="option" data-index="${i}">
        ${icon(e.icon)}<span>${esc(e.label)}</span><small>${esc(e.hint)}</small>
      </div>`;
    }).join('');
    if (start) {
      results.insertAdjacentHTML('beforeend',html);
      return;
    }
    results.innerHTML = html || '<div class="empty-state">Ничего не найдено</div>';
    input.removeAttribute('aria-activedescendant');
    results.scrollTop = 0;
    highlight(0);
  }
  function execute(i) {
    const entry = visible[i];
    if (!entry) return;
    dialog.close();
    entry.run();
  }
  function open() {
    const version = ++generation;
    input.value = '';
    const actions = [
      ['plus','Новый запуск команды','[data-action=new-run]'],
      ['chat','Новый чат','[data-action=new-chat]'],
      ['theme','Переключить тему','[data-action=theme]'],
      ['refresh','Обновить лимиты подписок','#btn-refresh-quota'],
      ['files','Библиотека','[data-nav=library]'],
    ];
    entries = actions.filter(([, ,selector]) => document.querySelector(selector)).map(([glyph,label,selector]) => ({
      icon:glyph, label, hint:'Действие', run:() => document.querySelector(selector)?.click()
    }));
    const files = (run, artifacts) => artifacts.map(a => ({
      icon:'file', label:a.name, hint:'Артефакт · '+title(run), key:a.summary,
      run:() => openFile(run.id, a.name)
    }));
    if (state.activeRun) entries.push(...files(state.activeRun,state.runArtifacts));
    for (const r of state.runs) entries.push({
      label:title(r), key:[r.id,r.goal].join(' '), hint:'Запуск', icon:'nodes', run:() => openRun(r.id)
    });
    for (const c of state.chats) entries.push({
      label:title(c), key:c.id, hint:'Чат', icon:'chat', run:() => openChat(c.id)
    });
    dialog.showModal();
    input.focus();
    render();

    // Index other boards on demand, leaving connections free for live streams.
    const pending = state.runs.filter(r => r.id !== state.activeRunId);
    async function indexBoards() {
      while (pending.length && dialog.open && version === generation) {
        const run = pending.shift();
        const artifacts = await api('/api/runs/'+encodeURIComponent(run.id)+'/artifacts').catch(() => []);
        if (version !== generation || !dialog.open) return;
        if (artifacts.length) {
          entries.push(...files(run,artifacts));
          render(true);
        }
      }
    }
    indexBoards();
  }
  document.querySelector('[data-action=palette]').addEventListener('click',open);
  document.addEventListener('keydown', e => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault();
      if (!e.repeat) dialog.open ? dialog.close() : open();
    } else if (dialog.open && !e.isComposing) {
      if (['ArrowUp','ArrowDown','Enter','Escape'].includes(e.key)) e.preventDefault();
      if (e.key === 'ArrowUp') highlight(selected - 1);
      if (e.key === 'ArrowDown') highlight(selected + 1);
      if (e.key === 'Enter') execute(selected);
      if (e.key === 'Escape') dialog.close();
    }
  });
  input.addEventListener('input',() => render());
  results.addEventListener('click', e => {
    const option = e.target.closest('[role=option]');
    if (option) execute(Number(option.dataset.index));
  });
  dialog.addEventListener('click', e => { if (e.target === dialog) dialog.close(); });
}

import {contextField} from './views/context.js';
import {saveDrafts, restoreDrafts, draftTarget, submitted} from './views/drafts.js';
import {follow} from './views/stream.js';
import {replaceOptions, setPickerValue} from './views/picker.js';
import {escapeHTML} from './markdown.js';
import {state, api, toast, normalizeAutonomyUI, formatAutonomyBadge, getSystemDefaultAutonomy, getActiveProfileTiers, defaultModelForBackend, renderBackendModelOptionsHTML} from './api.js';
import {selectLibraryEntity, starterTemplateForKind, kindMeta} from './views/library.js';
import {builder, models} from './views/role_builder.js';
import {openMemberModal, isActivelyExecutingRunStatus} from './views/room.js';

// Resolve session identity at event time, including after asynchronous navigation.
export function bindActions({
  selectChat, selectRun, closeSessionStreams, renderAll,
  saveQuotaInterval, refreshQuota, renderMainStage, renderSidebar,
  setMode, expandGoal, previewLaunch, isConnected,
  loadChatsList, openPromoteModal, currentSession, loadRunsList,
  openArtifact, loadCatalog, moveRunWindow,
}) {
  bindTopbarEvents({selectChat, selectRun, closeSessionStreams, renderAll});
  // Click delegation
  document.addEventListener('click', async (e) => {
    const target = e.target.closest('[data-action]');
    if (!target) return;
    saveDrafts();
    const action = target.dataset.action;

    switch (action) {
      case 'quota-auto':
        saveQuotaInterval(target.dataset.minutes);
        break;
      case 'refresh-quota':
        await refreshQuota();
        break;
      case 'open-add-member':
      case 'remove-run-member':
        openMemberModal(target.dataset.agent);
        break;
      case 'toggle-hide-retired':
        state.hideRetiredRoles = !state.hideRetiredRoles;
        renderMainStage();
        break;
      case 'load-earlier-run-events':
      case 'load-newer-run-events':
        await moveRunWindow(target, action === 'load-earlier-run-events');
        break;
      case 'room-metrics':
        state.roomMetrics=!state.roomMetrics;
        renderMainStage();
        break;
      case 'follow':
        if (state.tab === 'runs' && state.runWindowStart != null) {
          state.runWindowStart = null;
          renderMainStage();
        }
        follow();
        break;
      case 'metrics':
        target.setAttribute('aria-pressed', document.body.classList.toggle('metrics'));
        break;
      case 'wide':
        state.artWide = !state.artWide;
        renderMainStage();
        break;
      case 'sheet-node': {
        const sheet=target.closest('.drawing');
        for (const node of sheet.querySelectorAll('.node')) {
          node.classList.toggle('selected',node===target);
          node.setAttribute('aria-pressed',node===target);
        }
        const selector=`[data-role="${CSS.escape(target.dataset.agent)}"]`;
        const role=document.querySelector('#form-create-run '+selector+',.library-card '+selector);
        if (role) {
          role.scrollIntoView({block:'nearest'});
          role.querySelector('.pick')?.focus({preventScroll:true});
          role.parentElement.querySelectorAll('[data-role]').forEach(el=>el.classList.toggle('chosen',el===role));
        }
        break;
      }
      case 'sessions':
        state.sidebarTab = target.dataset.sidebarTab;
        renderSidebar();
        break;
      case 'close-artifacts':
      case 'mode':
        setMode(target.dataset.mode || state.prevMode);
        renderMainStage();
        break;
      case 'goal':
        if (!target.classList.contains('short')) expandGoal(target, !state.expanded);
        break;
      case 'trace':
      case 'configure':
        state.configure = action === 'configure';
        renderMainStage();
        break;
      case 'grant-all':
        target.form.querySelectorAll('[data-field=autonomy]').forEach(el => setPickerValue(el,'full-auto'));
        previewLaunch();
        break;
      case 'copy-code': {
        const block = target.closest('.md-codeblock');
        const code = block ? block.querySelector('code')?.textContent || '' : '';
        await navigator.clipboard?.writeText(code);
        toast('Фрагмент кода скопирован');
        break;
      }
      case 'new-chat':
        closeSessionStreams();
        state.tab = state.sidebarTab = 'chats';
        state.creatingChat = true;
        renderAll();
        break;
      case 'cancel-new-chat':
        if (state.activeChatId && !isConnected()) return selectChat(state.activeChatId);
        state.creatingChat = false;
        renderAll();
        break;
      case 'select-chat':
        await selectChat(target.dataset.id);
        break;
      case 'delete-chat': {
        e.stopPropagation();
        const id = target.dataset.id;
        await api(`/api/chats/${encodeURIComponent(id)}`, { method: 'DELETE' });
        await loadChatsList();
        if (state.activeChatId === id) {
          state.activeChatId = null;
          state.activeChat = null;
          if (state.tab !== 'chats' || state.creatingChat) {
            renderSidebar();
            return;
          }
          closeSessionStreams();
          if (state.chats.length > 0) {
            await selectChat(state.chats[0].id);
            return;
          }
          state.creatingChat = true;
        }
        renderAll();
        break;
      }
      case 'promote-queued-msg':
      case 'cancel-queued-msg':
      case 'stop-chat': {
        if (!state.activeChat || target.disabled) break;
        const chat = encodeURIComponent(state.activeChat.id);
        const id = encodeURIComponent(target.dataset.id);
        const promote = action === 'promote-queued-msg';
        const path = action === 'stop-chat' ? `cancel?message_id=${id}` : `queue/${id}${promote ? '/promote' : ''}`;
        target.disabled = true;
        try {
          await api(`/api/chats/${chat}/${path}`, {method: action === 'cancel-queued-msg' ? 'DELETE' : 'POST'});
        } catch (err) {
          toast(err.message);
        } finally {
          target.disabled = false;
        }
        break;
      }
      case 'edit-context': {
        const modal = document.getElementById('modal-root');
        const c = state.activeChat;
        modal.innerHTML = `<form id="form-context" class="modal-card" data-chat="${escapeHTML(c.id)}">
          <h3>Контекст чата</h3>
          <div class="modal-body">${contextField('edit', c)}</div>
          <div class="modal-actions">
            <button type="button" class="btn" data-action="close-modal">Отмена</button>
            <button class="btn btn-primary" type="submit">Сохранить</button>
          </div></form>`;
        restoreDrafts(c.id, state.activeRun?.id);
        modal.classList.remove('hidden');
        modal.querySelector('textarea').focus();
        break;
      }
      case 'open-promote-modal':
        openPromoteModal();
        break;
      case 'close-modal':
        document.getElementById('modal-root')?.classList.add('hidden');
        break;
      case 'jump-run': {
        const current = currentSession();
        await loadRunsList();
        if (current === currentSession()) await selectRun(target.dataset.id);
        break;
      }
      case 'jump-chat': {
        const current = currentSession();
        await loadChatsList();
        if (current === currentSession()) await selectChat(target.dataset.id);
        break;
      }
      case 'preset-curator': {
        const form = target.closest('form');
        if (!form) break;
        const personaSel = form.querySelector('#chat-persona');
        const autonomySel = form.querySelector('#chat-autonomy');
        const effortSel = form.querySelector('#chat-effort');
        const backendSel = form.querySelector('#chat-backend');
        const modelSel = form.querySelector('#chat-model');
        const curatorPersona = state.catalog.personas.find((x) => x.id === 'curator');
        const tiers = getActiveProfileTiers();
        const frontier = tiers && tiers.frontier;
        if (frontier && backendSel && Array.from(backendSel.parentElement.querySelector('template').content.querySelectorAll('option')).some((o) => o.value === frontier.backend)) {
          setPickerValue(backendSel, frontier.backend);
          state.chatExplicitBackend = frontier.backend;
          if (modelSel) {
            const preferredModel = frontier.model || defaultModelForBackend(frontier.backend);
            replaceOptions(modelSel, renderBackendModelOptionsHTML(frontier.backend, preferredModel));
            state.chatExplicitModel = modelSel.value;
          }
        }
        if (personaSel && curatorPersona) {
          setPickerValue(personaSel, 'curator');
        }
        if (autonomySel) {
          setPickerValue(autonomySel, 'full-auto');
        }
        if (effortSel) {
          setPickerValue(effortSel, 'high');
        }
        const targetSkills = new Set(['harness-meta', ...((curatorPersona && curatorPersona.suggested_skills) || [])]);
        form.querySelectorAll('input[name="chat-skill"]').forEach((cb) => {
          cb.checked = targetSkills.has(cb.value);
        });
        syncCuratorPresetButton(form);
        break;
      }
      case 'new-run':
        closeSessionStreams();
        state.tab = state.sidebarTab = 'runs';
        state.creatingRun = true;
        renderAll();
        break;
      case 'cancel-new-run':
        if (state.activeRunId && !isConnected()) return selectRun(state.activeRunId);
        state.creatingRun = false;
        renderAll();
        break;
      case 'select-run':
        await selectRun(target.dataset.id);
        break;
      case 'delete-run': {
        e.stopPropagation();
        const id = target.dataset.id;
        await api(`/api/runs/${encodeURIComponent(id)}`, { method: 'DELETE' });
        await loadRunsList();
        if (state.activeRunId === id) {
          state.activeRunId = null;
          state.activeRun = null;
          if (state.tab !== 'runs' || state.creatingRun) {
            renderSidebar();
            return;
          }
          closeSessionStreams();
          if (state.runs.length > 0) {
            await selectRun(state.runs[0].id);
            return;
          }
          state.creatingRun = true;
        }
        renderAll();
        break;
      }
      case 'filter-agent':
        state.configure = false;
        if (state.mode === 'graph') setMode('split');
        state.runWindowStart = null;
        state.runAgentFilter = target.dataset.agent || 'all';
        state.runMsgTarget = draftTarget(state.activeRunId) || (state.runAgentFilter !== 'all' ? state.runAgentFilter : '');
        renderMainStage();
        break;
      case 'chat-artifact':
        if (await selectRun(target.dataset.id)) openArtifact(target.dataset.name);
        break;
      case 'select-artifact':
        openArtifact(target.dataset.name);
        break;
      case 'artifact-doc':
      case 'toggle-artifact-raw':
        state.artifactRawMode = action==='toggle-artifact-raw';
        renderMainStage();
        break;
      case 'copy-artifact':
        if (state.selectedArtifact) {
          await navigator.clipboard?.writeText(state.selectedArtifact.content || '');
          toast(`Артефакт ${state.selectedArtifact.name} скопирован`);
        }
        break;
      case 'run-ctrl': {
        if (!state.activeRun) return;
        const op = target.dataset.op;
        const opLabels = { pause: 'пауза', resume: 'продолжен', wrapup: 'запрос итогового отчёта', stop: 'остановлен' };
        try {
          const updated = await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/${op}`, {
            method: 'POST',
            body: {},
          });
          state.activeRun = { ...state.activeRun, ...updated };
          await loadRunsList();
          toast(`Статус запуска: ${opLabels[op] || op}`);
          renderAll();
        } catch (err) {
          toast(`Ошибка (${op}): ${err.message}`);
        }
        break;
      }
      case 'resolve-perm-full-access': {
        const scope = target.dataset.scope;
        const targetId = target.dataset.target;
        const agentId = target.dataset.agent;
        const reqId = target.dataset.req;
        try {
          if (scope === 'chat') {
            const updated = await api(`/api/chats/${encodeURIComponent(targetId)}/model`, {
              method: 'POST',
              body: { autonomy: 'full-auto' },
            });
            if (state.activeChat && state.activeChat.id === targetId) {
              state.activeChat = { ...state.activeChat, ...updated };
            }
            try {
              await api(`/api/chats/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`, {
                method: 'POST',
                body: { allow: true },
              });
            } catch {
              // Already auto-resolved by SetAutonomy
            }
            toast('Запрос одобрен, для чата включён полный доступ');
          } else {
            const updated = await api(`/api/runs/${encodeURIComponent(targetId)}/autonomy`, {
              method: 'POST',
              body: { autonomy: 'full-auto', agent_id: '' },
            });
            if (state.activeRun && state.activeRun.id === targetId) {
              state.activeRun = { ...state.activeRun, ...updated };
            }
            try {
              await api(`/api/runs/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`, {
                method: 'POST',
                body: { agent_id: agentId, allow: true },
              });
            } catch {
              // Already auto-resolved by SetRunAutonomy
            }
            toast('Запрос одобрен, для всей команды включён полный доступ');
          }
          renderMainStage();
        } catch (err) {
          toast(`Ошибка разрешения: ${err.message}`);
        }
        break;
      }
      case 'resolve-perm': {
        const scope = target.dataset.scope;
        const targetId = target.dataset.target;
        const agentId = target.dataset.agent;
        const reqId = target.dataset.req;
        const allow = target.dataset.allow === '1';
        const url = scope === 'chat'
          ? `/api/chats/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`
          : `/api/runs/${encodeURIComponent(targetId)}/permissions/${encodeURIComponent(reqId)}`;
        try {
          await api(url, { method: 'POST', body: { agent_id: agentId, allow } });
          toast(allow ? 'Действие разрешено' : 'Действие отклонено');
        } catch (err) {
          toast(`Ошибка разрешения: ${err.message}`);
        }
        break;
      }
      case 'reply-ask-user': {
        if (!state.activeRun) return;
        const agentId = target.dataset.agent;
        const input = target.closest('.ask-reply').querySelector('input');
        const clear = submitted(input);
        const text = input ? input.value.trim() : '';
        if (!text) return;
        try {
          await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/messages`, {
            method: 'POST',
            body: { target_agent_id: agentId, text, interrupt: false },
          });
          clear();
          toast(`Ответ отправлен @${agentId}`);
        } catch (err) {
          toast(`Ошибка отправки ответа: ${err.message}`);
        }
        break;
      }
      case 'lib-kind':
        selectLibraryEntity(target.dataset.kind, null);
        renderAll();
        break;
      case 'select-entity':
        selectLibraryEntity(state.libraryKind, target.dataset.id);
        renderAll();
        break;
      case 'new-entity':
        state.creatingEntity = true;
        state.selectedEntityId = null;
        state.editorId = '';
        state.editorContent = starterTemplateForKind(state.libraryKind);
        state.validationResult = null;
        renderAll();
        break;
      case 'validate-entity': {
        syncEditorFromDOM();
        try {
          state.validationResult = await api('/api/catalog/validate', {
            method: 'POST',
            body: {
              kind: state.libraryKind,
              id: state.editorId.trim(),
              content: state.editorContent,
            },
          });
          renderMainStage();
        } catch (err) {
          toast(`Ошибка проверки: ${err.message}`);
        }
        break;
      }
      case 'save-entity': {
        syncEditorFromDOM();
        const id = state.editorId.trim();
        if (!id) {
          toast('Укажите ID (slug) строчными латинскими буквами');
          return;
        }
        try {
          const res = await api('/api/catalog/upsert', {
            method: 'POST',
            body: {
              kind: state.libraryKind,
              id,
              content: state.editorContent,
            },
          });
          toast(`Сохранено: ${kindMeta(state.libraryKind).singular.toLowerCase()} «${id}»`);
          await loadCatalog();
          selectLibraryEntity(state.libraryKind, id);
          state.validationResult = { valid: (res.issues || []).length === 0, issues: res.issues || [] };
          renderAll();
        } catch (err) {
          if (err.data && Array.isArray(err.data.issues)) {
            state.validationResult = { valid: false, issues: err.data.issues };
            renderMainStage();
          } else {
            toast(`Ошибка сохранения: ${err.message}`);
          }
        }
        break;
      }
      default:
        break;
    }
  });

  // Change delegation (e.g., team preview on run form, persona suggested skills, & live autonomy selectors)
  document.addEventListener('change', async (e) => {

    if (e.target.name === 'team_id') {
      e.target.form.querySelector('.builder').innerHTML = builder(state.catalog.teams.find(t => t.id === e.target.value));
    }
    if (e.target.dataset.field === 'backend') {
      e.target.closest('.role').querySelector('[data-field=model]').closest('label').outerHTML = models(e.target.value);
    }
    if (e.target.form?.id==='form-create-run') previewLaunch();
    if (e.target && e.target.id === 'chat-backend') {
      const nextBackend = e.target.value || 'agy';
      state.chatExplicitBackend = nextBackend;
      state.chatExplicitModel = defaultModelForBackend(nextBackend);
      const modelSel = document.getElementById('chat-model');
      if (modelSel) {
        replaceOptions(modelSel, renderBackendModelOptionsHTML(nextBackend, state.chatExplicitModel));
      }
    }
    if (e.target && e.target.id === 'chat-model') {
      if (e.target.value === '__custom__') {
        const custom = window.prompt('Введите ID модели:', state.chatExplicitModel || '');
        const bk = document.getElementById('chat-backend')?.value || state.chatExplicitBackend || 'agy';
        if (custom && custom.trim()) {
          state.chatExplicitModel = custom.trim();
        }
        replaceOptions(e.target, renderBackendModelOptionsHTML(bk, state.chatExplicitModel || defaultModelForBackend(bk)));
      } else {
        state.chatExplicitModel = e.target.value;
      }
    }
    if (e.target && e.target.id === 'live-chat-backend') {
      const nextBackend = e.target.value || 'agy';
      const liveModelSel = document.getElementById('live-chat-model');
      if (liveModelSel) {
        const nextModel = (state.activeChat && state.activeChat.backend === nextBackend)
          ? state.activeChat.model
          : defaultModelForBackend(nextBackend);
        replaceOptions(liveModelSel, renderBackendModelOptionsHTML(nextBackend, nextModel));
      }
    }
    if (e.target && e.target.id === 'live-chat-model') {
      if (e.target.value === '__custom__') {
        const bk = document.getElementById('live-chat-backend')?.value || (state.activeChat && state.activeChat.backend) || 'agy';
        const fallback = (state.activeChat && state.activeChat.model) || defaultModelForBackend(bk);
        const custom = window.prompt('Введите ID модели:', fallback);
        const chosen = (custom && custom.trim()) ? custom.trim() : fallback;
        replaceOptions(e.target, renderBackendModelOptionsHTML(bk, chosen));
      }
    }
    if (['live-chat-model', 'live-chat-effort', 'live-chat-backend'].includes(e.target.id)) {
      if (!state.activeChat) return;
      const backend = document.getElementById('live-chat-backend')?.value || '';
      const model = document.getElementById('live-chat-model')?.value || '';
      const effort = document.getElementById('live-chat-effort')?.value || '';
      try {
        const updated = await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/model`, {
          method: 'POST',
          body: { backend, model, effort },
        });
        state.activeChat = { ...state.activeChat, ...updated };
        await loadChatsList();
        toast(`Модель изменена: ${updated.backend} / ${updated.model}`);
        renderSidebar();
      } catch (err) {
        toast(`Ошибка смены модели: ${err.message}`);
      }
    }
    if (e.target && e.target.id === 'chat-persona') {
      const form = e.target.closest('form');
      const p = state.catalog.personas.find((x) => x.id === e.target.value);
      const suggested = Array.isArray(p?.suggested_skills) ? p.suggested_skills : [];
      document.querySelectorAll('input[name="chat-skill"]').forEach((cb) => {
        cb.checked = suggested.includes(cb.value);
      });
      const autonomySel = document.getElementById('chat-autonomy');
      if (autonomySel) {
        setPickerValue(autonomySel, p?.default_autonomy
          ? normalizeAutonomyUI(p.default_autonomy)
          : getSystemDefaultAutonomy());
      }
      const effortSel = document.getElementById('chat-effort');
      if (effortSel && p?.default_effort) {
        setPickerValue(effortSel, p.default_effort);
      }
      if (form) syncCuratorPresetButton(form);
    }
    if (e.target && (['chat-autonomy', 'chat-effort'].includes(e.target.id) || e.target.name === 'chat-skill')) {
      const form = e.target.closest('form');
      if (form) syncCuratorPresetButton(form);
    }
    if (e.target && e.target.id === 'live-chat-autonomy' && state.activeChat) {
      const chosen = e.target.value;
      try {
        const updated = await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/model`, {
          method: 'POST',
          body: { autonomy: chosen },
        });
        state.activeChat = { ...state.activeChat, ...updated };
        await loadChatsList();
        toast(`Доступ чата: ${formatAutonomyBadge(updated.autonomy)}`);
        renderAll();
      } catch (err) {
        toast(`Ошибка смены доступа: ${err.message}`);
      }
    }
    if (e.target && e.target.id === 'live-run-autonomy' && state.activeRun) {
      const chosen = e.target.value;
      if (!chosen || chosen === 'mixed') return;
      try {
        const updated = await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/autonomy`, {
          method: 'POST',
          body: { autonomy: chosen, agent_id: '' },
        });
        state.activeRun = { ...state.activeRun, ...updated };
        await loadRunsList();
        toast(`Доступ команды: ${formatAutonomyBadge(chosen)}`);
        renderAll();
      } catch (err) {
        toast(`Ошибка смены доступа: ${err.message}`);
      }
    }
    if (e.target && e.target.id === 'run-msg-target') {
      state.runMsgTarget = e.target.value || '';
    }
  });

  // Enter-to-send in Single Chat and Team Room composers (Shift+Enter for newline)
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && !e.isComposing && !e.defaultPrevented && !document.querySelector('dialog[open]')) {
      const modal = document.getElementById('modal-root');
      if (!modal.classList.contains('hidden')) modal.classList.add('hidden');
      else if (document.querySelector('.artifacts-pane')) {
        setMode(state.prevMode);
        renderMainStage();
        document.querySelector('[data-mode=artifacts]')?.focus();
      }
    }
    if (e.target && e.target.id === 'chat-input' && e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      document.getElementById('form-send-chat')?.requestSubmit();
    }
    if (e.target && e.target.id === 'run-msg-input' && e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      document.getElementById('form-send-run-msg')?.requestSubmit();
    }
  });
}

function bindTopbarEvents({selectChat, selectRun, closeSessionStreams, renderAll}) {
  document.querySelectorAll('.top-tab').forEach((btn) => {
    btn.addEventListener('click', async () => {
      document.getElementById('toast-container').replaceChildren();
      saveDrafts();
      const tab=btn.dataset.nav;
      if (tab==='chats') {
        const id=state.activeChatId || state.chats[0]?.id;
        if (id) return selectChat(id);
        state.creatingChat=true;
      } else if (tab==='runs') {
        const id=state.activeRunId || state.runs[0]?.id;
        if (id) return selectRun(id);
        state.creatingRun=true;
      }
      closeSessionStreams();
      state.tab=tab;
      if (tab==='chats' || tab==='runs') state.sidebarTab=tab;
      if (state.tab === 'library' && !state.selectedEntityId && !state.creatingEntity) {
        selectLibraryEntity(state.libraryKind, null);
      }
      renderAll();
    });
  });
}

function syncCuratorPresetButton(form) {
  const btn = form?.querySelector('[data-action="preset-curator"]');
  if (!btn) return;
  const personaVal = form.querySelector('#chat-persona')?.value || '';
  const autonomyVal = form.querySelector('#chat-autonomy')?.value || '';
  const effortVal = form.querySelector('#chat-effort')?.value || '';
  const hasMeta = Boolean(form.querySelector('input[name="chat-skill"][value="harness-meta"]')?.checked);
  const active = personaVal === 'curator' && autonomyVal === 'full-auto' && effortVal === 'high' && hasMeta;
  btn.setAttribute('aria-pressed', String(active));
  const actionEl = btn.querySelector('.curator-preset-action');
  if (actionEl) {
    actionEl.textContent = active ? 'Активен ✓' : 'Применить';
  }
}

function syncEditorFromDOM() {
  const idInput = document.getElementById('lib-entity-id');
  const contentArea = document.getElementById('lib-editor-content');
  if (idInput) state.editorId = idInput.value;
  if (contentArea) state.editorContent = contentArea.value;
}

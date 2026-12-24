import {isActivelyExecutingRunStatus} from './views/room.js';
import {contextPaths} from './views/context.js';
import {submitted} from './views/drafts.js';
import {follow} from './views/stream.js';
import {state, api, toast} from './api.js';
import {overrides} from './views/role_builder.js';

function messageID() {
  return crypto.randomUUID?.() || Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('');
}

const pendingChat = new Map();

export function bindSubmissions({
  currentSession, selectChat, selectRun, loadChatsList, loadRunsList, renderAll, renderMainStage,
}) {
  document.addEventListener('submit', async (e) => {
    const form = e.target;
    if (!form || !form.id) return;
    e.preventDefault();

    const generation = currentSession();
    if (form.id === 'form-add-run-member' || form.id === 'form-remove-run-member') {
      const {run,agent} = form.dataset;
      if (run !== state.activeRunId || form.getAttribute('aria-busy') === 'true') return;
      const data = new FormData(form);
      const path = '/api/runs/'+encodeURIComponent(run)+'/members';
      form.setAttribute('aria-busy','true');
      try {
        const updated = agent
          ? await api(path+'/'+encodeURIComponent(agent), {method:'DELETE'})
          : await api(path, {method:'POST', body:{
              ...Object.fromEntries(data), role_id:data.get('role_id').trim(),
              skills:data.getAll('skills'), peers:data.getAll('peers'), scope:'permanent',
            }});
        form.closest('#modal-root')?.classList.add('hidden');
        if (generation !== currentSession() || state.activeRunId !== run) return;
        if ((updated.topology_rev || 0) >= (state.activeRun.topology_rev || 0)) {
          state.activeRun = updated;
          renderMainStage();
        }
      } catch (err) {
        toast(err.message);
      } finally {
        form.removeAttribute('aria-busy');
      }
      return;
    }
    if (form.id === 'form-context') {
      const id = form.dataset.chat;
      const clear = submitted(form.elements.context_paths);
      try {
        const chat = await api(`/api/chats/${encodeURIComponent(id)}/context`, {
          method: 'POST', body: {context_paths: contextPaths(new FormData(form))},
        });
        clear();
        form.closest('#modal-root')?.classList.add('hidden');
        if (generation === currentSession() && state.activeChatId === id) {
          state.activeChat = chat;
          renderMainStage();
        }
      } catch (err) {
        toast(`Ошибка контекста: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-create-chat') {
      const clearPaths = submitted(form.elements.context_paths);
      const fd = new FormData(form);
      const skills = Array.from(form.querySelectorAll('input[name="chat-skill"]:checked')).map((el) => el.value);
      const clear = submitted(form.querySelector('#chat-initial-prompt'));
      const initialPrompt = String(fd.get('initial_prompt') || '').trim();
      const payload = {
        backend: String(fd.get('backend') || ''),
        model: String(fd.get('model') || ''),
        effort: String(fd.get('effort') || ''),
        persona_id: String(fd.get('persona_id') || ''),
        autonomy: String(fd.get('autonomy') || ''),
        context_paths: contextPaths(fd),
        cwd: String(fd.get('cwd') || '').trim(),
        skills,
      };
      try {
        const created = await api('/api/chats', { method: 'POST', body: payload });
        if (initialPrompt) {
          await api(`/api/chats/${encodeURIComponent(created.id)}/messages`, {
            method:'POST',body:{text:initialPrompt, message_id:messageID()},
          });
        }
        clearPaths();
        clear();
        await loadChatsList();
        if (generation === currentSession()) await selectChat(created.id);
      } catch (err) {
        toast(`Ошибка создания чата: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-send-chat') {
      if (!state.activeChat) return;
      const input = document.getElementById('chat-input');
      const text = input ? input.value.trim() : '';
      if (!text) return;
      const chatId = state.activeChat.id;
      const interrupt = !!document.getElementById('chat-msg-interrupt')?.checked;
      // Ignore repeated Enter on an unacknowledged draft. A new draft stays editable.
      const previous = pendingChat.get(chatId);
      const retry = previous?.text === text && previous.interrupt === interrupt;
      if (retry && previous.sending) return;
      const request = {text, interrupt, message_id: retry ? previous.message_id : messageID(), sending: true};
      pendingChat.set(chatId, request);
      const clear = submitted(input);
      follow();
      try {
        await api(`/api/chats/${encodeURIComponent(chatId)}/messages`, {
          method: 'POST',
          body: {text, interrupt, message_id: request.message_id},
        });
        if (pendingChat.get(chatId) === request) pendingChat.delete(chatId);
        clear();
      } catch (err) {
        request.sending = false;
        toast(`Ошибка отправки: ${err.message}`);
      }
      return;
    }

    if (form.id === 'configure') {
      const runId = state.activeRun.id;
      const id = state.runAgentFilter;
      const path = '/api/runs/' + encodeURIComponent(runId);
      try {
        await api(path+'/members/'+encodeURIComponent(id), {method:'POST',body:overrides(form)[id]});
        const latest = await api(path+'?events=0');
        if (generation === currentSession() && state.activeRunId === runId) {
          state.activeRun = latest;
          if (state.runAgentFilter !== id || state.tab !== 'runs' || state.creatingRun) return;
          state.configure = false;
          toast(`Обновлена роль @${id}`);
          renderMainStage();
        }
      } catch (err) { toast(err.message); }
      return;
    }
    if (form.id === 'form-promote-chat') {
      if (!state.activeChat) return;
      const clearPaths = submitted(form.elements.context_paths);
      const fd = new FormData(form);
      const unattended = form.querySelector('input[name="unattended"]')?.checked || false;
      try {
        const runRec = await api(`/api/chats/${encodeURIComponent(state.activeChat.id)}/promote`, {
          method: 'POST',
          body: {
            member_overrides: overrides(form),
            team_id: String(fd.get('team_id') || ''),
            goal: String(fd.get('goal') || ''),
            context_paths: contextPaths(fd),
            cwd: String(fd.get('cwd') || ''),
            autonomy: String(fd.get('autonomy') || ''),
            unattended,
          },
        });
        clearPaths();
        document.getElementById('modal-root')?.classList.add('hidden');
        toast(`Чат передан команде (${runRec.id})`);
        await loadRunsList();
        if (generation === currentSession()) await selectRun(runRec.id);
      } catch (err) {
        toast(`Ошибка передачи команде: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-create-run') {
      const clearPaths = submitted(form.elements.context_paths);
      const fd = new FormData(form);
      const maxTurnsVal = Number(fd.get('max_total_turns') || 0);
      const unattendedChecked = document.getElementById('run-unattended')?.checked;
      const body = {
        member_overrides: overrides(form),
        team_id: String(fd.get('team_id') || ''),
        goal: String(fd.get('goal') || '').trim(),
        context_paths: contextPaths(fd),
        cwd: String(fd.get('cwd') || '').trim(),
        autonomy: String(fd.get('autonomy') || ''),
        max_wall_time: String(fd.get('max_wall_time') || '').trim(),
        max_total_turns: maxTurnsVal > 0 ? maxTurnsVal : 0,
      };
      if (unattendedChecked) {
        body.unattended = true;
      }
      try {
        const clear = submitted(form.querySelector('#run-goal'));
        const runRec = await api('/api/runs', { method: 'POST', body });
        clearPaths();
        clear();
        await loadRunsList();
        if (generation === currentSession()) await selectRun(runRec.id);
      } catch (err) {
        toast(`Ошибка запуска: ${err.message}`);
      }
      return;
    }

    if (form.id === 'form-send-run-msg') {
      if (!state.activeRun) return;
      const targetAgent = document.getElementById('run-msg-target')?.value || '';
      const input = document.getElementById('run-msg-input');
      const interruptEl = document.getElementById('run-msg-interrupt');
      const interrupt = Boolean(interruptEl && !interruptEl.disabled && interruptEl.checked);
      const text = input ? input.value.trim() : '';
      if (!text) return;
      const clear = submitted(input);
      if (state.runWindowStart != null) {
        state.runWindowStart = null;
        renderMainStage();
      }
      follow();
      const runId = state.activeRun.id;
      const wasActive = isActivelyExecutingRunStatus(state.activeRun.status);
      try {
        await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}/messages`, {
          method: 'POST',
          body: { target_agent_id: targetAgent, text, interrupt },
        });
        clear();
        if (generation !== currentSession() || state.activeRunId !== runId) return;
        if (!wasActive) {
          const latest = await api(`/api/runs/${encodeURIComponent(state.activeRun.id)}?events=0`);
          if (generation !== currentSession()) return;
          if (state.activeRun && state.activeRun.id === latest.id) {
            state.activeRun = latest;
            state.runArtifacts = latest.artifacts || [];
          }
          await loadRunsList();
          renderAll();
          toast(`Запуск продолжен → @${targetAgent}`);
        } else {
          toast(`Сообщение отправлено @${targetAgent}`);
        }
      } catch (err) {
        toast(`Ошибка отправки сообщения: ${err.message}`);
      }
    }
  });
}

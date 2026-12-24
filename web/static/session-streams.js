import {state, api, parsePayload, toast} from './api.js';
import {fragment, patch} from './views/patch.js';
import {scheduleFeed} from './views/stream.js';
import {updateChatTurn, renderChatQueue} from './views/chat.js';
import {graph} from './graph.js';

export function connectChatSSE(chatId, afterSeq, signal, {
  renderSidebar, renderMainStage, loadChatsList, loadRunsList, loadCatalog,
}) {
  const source = new EventSource(`/api/chats/${encodeURIComponent(chatId)}/events?after_seq=${afterSeq}`);
  signal.addEventListener('abort', () => source.close(), {once:true});
  source.onmessage = (e) => {
    if (signal.aborted || state.activeChatId !== chatId) return;
    if (!state.activeChat) return;
    let ev = null;
    try { ev = JSON.parse(e.data); } catch { return; }
    if (!ev) return;

    if (!(ev.seq > afterSeq)) return;
    afterSeq = ev.seq;
    state.chatEvents.push(ev);

    if (ev.type.startsWith('chat_message_')) {
      const p = parsePayload(ev);
      if (Array.isArray(p.queued_messages)) state.activeChat.queued_messages = p.queued_messages;
      if (ev.type !== 'chat_message_started') {
        const tray = document.getElementById('chat-queue');
        if (tray) tray.innerHTML = renderChatQueue(state.activeChat.queued_messages);
        return;
      }
      state.activeChat.active_message_id = p.message_id;
    }
    if (ev.type === 'chat_message_started' || ev.type === 'user_message' || ev.type === 'thought_delta' || ev.type === 'text_delta' || ev.type === 'tool_call') {
      if (!state.chatGenerating) {state.chatGenerating = true;renderSidebar();}
    }
    if (ev.type === 'assistant_message' || ev.type === 'turn_failed' || ev.type === 'turn_cancelled') {
      state.activeChat.active_message_id = '';
      state.chatGenerating = false;
      loadChatsList().then(renderSidebar);
    }
    if (ev.type === 'session_info') {
      const p = parsePayload(ev);
      if (p.title && state.activeChat) {
        state.activeChat.title = p.title;
        loadChatsList().then(renderSidebar);
      }
    }
    if (ev.type === 'autonomy_updated') {
      const p = parsePayload(ev);
      if (p.autonomy && state.activeChat) {
        state.activeChat.autonomy = p.autonomy;
      }
    }
    if (ev.type === 'chat_spawned_run' || ev.type === 'curator_run_update') {
      loadRunsList().then(() => {
        renderSidebar();
        if (!signal.aborted && state.tab === 'chats' && !state.creatingChat && state.activeChatId === chatId) {
          renderMainStage();
        }
      });
    }
    if (ev.type === 'meta_entity_upserted' || ev.type === 'meta_entity_deleted') {
      loadCatalog();
    }

    if (state.tab === 'chats' && !state.creatingChat) {
      if (['thought_delta','text_delta','tool_call','tool_call_update'].includes(ev.type)) {
        scheduleFeed(updateChatTurn);
      } else if (ev.type !== 'usage_update') renderMainStage();
    }
  };
}

const syncRunTypes = new Set([
  'member_added', 'member_removed', 'topology_updated',
  'run_started', 'run_continued', 'run_waiting_user', 'user_message', 'agent_hibernated', 'agent_resumed',
  'turn_started', 'turn_completed', 'turn_cancelled_or_failed',
  'permission_requested', 'permission_resolved', 'agent_asked_user',
  'artifact_updated', 'member_updated', 'autonomy_updated', 'run_wrapping_up', 'run_paused', 'run_resumed',
  'run_completed', 'run_failed', 'run_stopped',
]);

export function connectRunSSE(runId, lastSeq, signal, {
  renderMainStage, updateRoomStatus, updateRoomMetrics, paintRunFeed, loadArtifactContent,
}) {
  const path = '/api/runs/' + encodeURIComponent(runId);
  const source = new EventSource(path+'/events?after_seq='+lastSeq);
  const active = () => !signal.aborted && state.activeRunId === runId;
  signal.addEventListener('abort', () => {
    source.close();
    clearTimeout(timer);
    cancelAnimationFrame(frame);
  }, {once:true});
  let timer, frame, statusDirty = false, historyDirty = false, metricsDirty = false;

  function scheduleRoom(status, history) {
    if (state.tab !== 'runs' || state.creatingRun) return;
    statusDirty ||= status;
    historyDirty ||= history;
    if (frame) return;
    frame = requestAnimationFrame(()=>{
      frame = null;
      if (!active()) return;
      const stage = document.getElementById('main-stage');
      if (stage.querySelector('.run-cockpit')?.dataset.id !== runId) return;
      if (statusDirty) updateRoomStatus(stage);
      if (metricsDirty || statusDirty) updateRoomMetrics(stage);
      const canvas = stage.querySelector('.canvas');
      if (canvas) {
        const team = state.catalog.teams.find(t=>t.id === state.activeRun.team_id);
        patch(canvas,fragment(graph(state.activeRun,team,state.runEvents,state.runAgentFilter)));
      }
      if (historyDirty) paintRunFeed(stage.querySelector('.team-history'));
      statusDirty = historyDirty = metricsDirty = false;
    });
  }

  let syncing = false, pending = false;
  function scheduleRunSync() {
    if (syncing) {
      pending = true;
      return;
    }
    syncing = true;
    timer = setTimeout(async ()=>{
      if (!active()) return;
      pending = false;
      try {
        const latest = await api(path+'?events=0', {signal});
        if (!active()) return;
        const previous = state.activeRun;
        if ((latest.topology_rev || 0) < (previous.topology_rev || 0)) return;
        const changed = previous.topology_rev !== latest.topology_rev || previous.status !== latest.status;
        state.runPendingSeq = 'pending_questions' in latest ? latest.last_seq : 0;
        state.runPendingPermissions = latest.pending_permissions || [];
        state.runPendingQuestions = latest.pending_questions || [];
        mergeToolCounts(latest);
        state.activeRun = latest;
        state.runArtifacts = latest.artifacts || [];
        if (changed && state.tab === 'runs' && !state.creatingRun) renderMainStage();
        const selected = state.runArtifacts.find(a=>a.name === state.selectedArtifactName) || state.runArtifacts[0];
        if (selected && (selected.name !== state.selectedArtifact?.name || selected.revision !== state.selectedArtifact?.revision)) {
          await loadArtifactContent(runId,selected.name,false);
          if (!active()) return;
        }
        scheduleRoom(true,true);
        if (document.getElementById('run-feed-stream')) scheduleFeed(paintRunFeed);
      } catch (err) {
        if (active()) toast('Не удалось обновить запуск: '+err.message);
      } finally {
        syncing = false;
        if (active() && pending) scheduleRunSync();
      }
    },200);
  }

  // Count actual calls, never their progress updates. A snapshot can already
  // include a call queued for SSE delivery, so use the journal as a lower bound.
  const tools = new Map();
  const calls = new Map();
  let totalCalls = 0;
  function recordCall(ev) {
    totalCalls++;
    calls.set(ev.agent_id,(calls.get(ev.agent_id) || 0) + 1);
    tools.set(ev.agent_id,parsePayload(ev).tool_call_id);
  }
  function mergeToolCounts(run) {
    if (run.metrics) run.metrics.total_tool_calls = Math.max(run.metrics.total_tool_calls || 0,totalCalls);
    for (const [id,count] of calls) {
      const agent = run.agents?.[id];
      if (agent) agent.tool_calls = Math.max(agent.tool_calls || 0,count);
    }
  }
  for (const ev of state.runEvents) if (ev.type === 'tool_call') recordCall(ev);
  source.onmessage = e => {
    if (!active()) return;
    let ev;
    try { ev = JSON.parse(e.data); } catch { return; }
    if (!ev || !(ev.seq > lastSeq)) return;
    lastSeq = ev.seq;
    state.runEvents.push(ev);
    if (ev.type === 'permission_resolved') {
      const id = parsePayload(ev).permission?.request_id;
      if (id) state.runPendingPermissions = state.runPendingPermissions.filter(p=>p.request_id !== id);
    } else if (ev.type === 'user_message') {
      const target = parsePayload(ev).to || ev.agent_id;
      if (target) state.runPendingQuestions = state.runPendingQuestions.filter(q=>q.agent_id !== target || q.seq > ev.seq);
    }
    if (ev.type === 'topology_updated' || ev.type === 'member_removed') {
      const p = parsePayload(ev);
      const run = state.activeRun;
      if ((p.topology_rev || 0) >= (run.topology_rev || 0)) {
        if (p.topology?.members) {
          run.topology = p.topology;
          run.topology_rev = p.topology_rev;
        } else if (ev.type === 'member_removed') {
          const id = p.agent_id || ev.agent_id;
          const member = run.topology?.members?.find(m=>m.id === id);
          if (member) {
            member.retired_at = p.retired_at || ev.timestamp;
            member.retire_reason = p.reason;
          }
          if (Object.hasOwn(run.agents || {},id) && run.agents[id]) run.agents[id].status = 'retired';
        }
        if (state.tab === 'runs' && !state.creatingRun) renderMainStage();
      }
    }

    const delta = ev.type === 'thought_delta' || ev.type === 'text_delta';
    const tool = ev.type === 'tool_call' || ev.type === 'tool_call_update';
    if (tool) {
      const agent = state.activeRun.agents?.[ev.agent_id];
      const p = parsePayload(ev);
      if (ev.type === 'tool_call') {
        recordCall(ev);
        mergeToolCounts(state.activeRun);
        metricsDirty = true;
      }
      if (agent && (!tools.has(ev.agent_id) || tools.get(ev.agent_id) === p.tool_call_id)) {
        const done = ['completed','failed','cancelled'].includes(p.tool_status);
        agent.current_tool = done ? '' : p.tool_name || agent.current_tool;
        agent.status = done ? 'thinking' : 'tool';
      }
    }
    if (syncRunTypes.has(ev.type)) scheduleRunSync();
    if (delta || tool) {
      if (state.runAgentFilter === ev.agent_id && document.getElementById('run-feed-stream')) scheduleFeed(paintRunFeed);
      if (tool) scheduleRoom(false,false);
      return;
    }
    if (ev.type === 'usage_update') return;
    if (document.getElementById('run-feed-stream')) scheduleFeed(paintRunFeed);
    scheduleRoom(false,true);
  };
}

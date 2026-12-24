"""Offline Chromium graph benchmark. Run with --harness-bin ./bin/harness.

JSON lines per viewport/theme. Timings in ms. Overlaps and small hit targets
are diagnostics, so the same workload can measure pre-fix builds.
"""
import argparse
import json
import sys
import tempfile
from pathlib import Path

sys.dont_write_bytecode = True
from ui_stress_bench import ensure_playwright_env, start_mocked_daemon, stamp_run, write_json, write_jsonl


def seed(home):
    run = "run_graph_scale"
    folder = home / "state" / "runs" / run
    ids = [f"worker_{i:02}" for i in range(25)]
    record = {
        "id": run, "team_id": "scale", "goal": "Graph scale", "status": "running",
        "entry_agent_id": ids[0], "agents": {
            a: dict(agent_id=a, status="thinking", model="Example model") for a in ids
        },
    }
    events = []

    def add(agent, kind, **payload):
        events.append(dict(seq=len(events)+1, agent_id=agent, type=kind, payload=payload))

    for peer in ids[1:]:
        for sender, target in [(ids[0], peer), (peer, ids[0])]:
            add(sender, "message_queued", to=target, message_id=str(len(events)), summary="Task")
    for agent in ids:
        add(agent, "tool_call", tool_call_id=agent, tool_name="probe")
        for _ in range(400):
            add(agent, "tool_call_update", tool_call_id=agent, tool_status="running", tool_name="probe")
    stamp_run(record, events)
    write_json(folder / "run.json", record)
    write_jsonl(folder / "events.jsonl", events)
    return len(events)


MEASURE = """async () => {
  const {state} = await import('/static/api.js');
  const {graph} = await import('/static/graph.js');
  const {fragment, patch} = await import('/static/views/patch.js');
  const canvas = document.querySelector('.canvas');
  const run = state.activeRun, events = state.runEvents;
  const ids = Object.keys(run.agents);
  const team = {adjacency: {[run.entry_agent_id]: ids.filter(id => id !== run.entry_agent_id)}};
  const frame = () => new Promise(resolve => requestAnimationFrame(resolve));
  const times = [], frames = [], tasks = [];
  const observer = new PerformanceObserver(list => tasks.push(...list.getEntries()));
  const initialHeight = canvas.querySelector('.frame').getBoundingClientRect().height;
  // Real room initially has no catalog match. Then exercise a wide fan with return edges.
  await frame();
  for (let i = 0; i < 35; i++) {
    if (i === 5) observer.observe({type:'longtask'});
    const start = performance.now();
    const id = ids[i % ids.length];
    events.push({seq:events.at(-1).seq+1, agent_id:id, type:'tool_call_update',
                 payload:{tool_call_id:id, tool_name:'probe-'+i, tool_status:'running'}});
    patch(canvas,fragment(graph(run,team,events,'all')));
    canvas.querySelector('.drawing').getBoundingClientRect();
    const elapsed = performance.now()-start;
    await frame();
    if (i >= 5) {
      times.push(elapsed);
      frames.push(performance.now()-start);
    }
  }
  tasks.push(...observer.takeRecords());
  observer.disconnect();
  function stats(values) {
    values.sort((a,b)=>a-b);
    const at = p => +values[Math.ceil(p*values.length)-1].toFixed(2);
    return {median:at(.5),p95:at(.95)};
  }
  const rects = selector => [...canvas.querySelectorAll(selector)].map(n=>n.getBoundingClientRect());
  function overlaps(boxes) {
    return boxes.reduce((sum,a,i)=>sum+boxes.slice(i+1).filter(b=>
      a.left<b.right && a.right>b.left && a.top<b.bottom && a.bottom>b.top).length,0);
  }
  const nodes = rects('.frame');
  const cards = canvas.querySelectorAll('.node');
  const role = canvas.querySelector('.t-role');
  const rolePx = parseFloat(getComputedStyle(role).fontSize)*role.getScreenCTM().a;
  const hits = [...cards].filter(card=>{
    card.scrollIntoView({block:'center',inline:'nearest',behavior:'instant'});
    const r = card.querySelector('.frame').getBoundingClientRect();
    return document.elementFromPoint(r.x+r.width/2,r.y+r.height/2)?.closest('.node') === card;
  });
  const offset = canvas.scrollTop;
  patch(canvas,fragment(graph(run,team,events,ids[0])));
  const scrollStable = canvas.scrollTop === offset;
  canvas.scrollTop = canvas.scrollLeft = 0;
  if (!canvas.textContent.includes('probe-34')) throw Error('Missing last tool update');
  return {theme:document.documentElement.dataset.theme, width:innerWidth, history:events.length-35,
    svg:stats(times), frame:stats(frames), longTasks:tasks.length, dom:document.querySelectorAll('*').length,
    nodes:nodes.length, edges:rects('.wire').length, nodeOverlaps:overlaps(nodes),
    labelOverlaps:overlaps(rects('text.count')), initialHeight, height:nodes[0].height,
    rolePx, scrollStable, badges:rects("text.count").length, centerHits:hits.length};
}"""


CHECK = """async strict => {
  if (strict) {
    const {renderMarkdown} = await import('/static/markdown.js');
    const block = document.createElement('div');
    const literal = '<span>literal & text</span>';
    for (const complete of [false, true]) {
      block.innerHTML = renderMarkdown(['~~~svg',literal,...(complete ? ['~~~'] : [])].join('\\n'));
      if (block.querySelector('code')?.textContent !== literal || block.querySelector('code span')
          || block.querySelector('.md-code-lang')?.textContent !== (complete ? 'svg' : 'svg · поток…'))
        throw Error('Incorrect fenced block');
    }
  }
  const {GraphSummary, graph} = await import('/static/graph.js');
  if (!GraphSummary) return; // Baseline binary
  const {fragment, patch} = await import('/static/views/patch.js');
  const {state} = await import('/static/api.js');
  const run = state.activeRun, ids = Object.keys(run.agents);
  const [a,b,c] = ids;
  const team = {members:ids.map(id=>({id})), adjacency:{[a]:[b,c], [b]:ids.slice(3)}};
  if (strict) {
    const {graphTopology} = await import('/static/graph.js');
    const live = graphTopology(team, {agents:{[a]:{}, [c]:{}, extra:{}}});
    if (live.ids.join() !== [a,c,'extra'].join() || live.adj[a].join() !== c ||
        graphTopology(team, {agents:{}}).ids.length || graphTopology(team, {}).ids.length !== ids.length)
      throw Error('Snapshot membership and template diverged');
  }
  const canvas = document.querySelector('.canvas');
  const counts = [...canvas.querySelectorAll('text.count')];
  if (counts.length !== 48) throw Error('Missing star badges');
  const events = [];
  const paint = () => patch(canvas,fragment(graph(run,team,events,'all')));
  function step(type, agent_id, payload={}) {
    events.push({type,agent_id,payload});
    paint();
    const full = fragment(graph(run,team,events.slice(),'all'));
    if (!canvas.isEqualNode(full)) throw Error('Snapshot mismatch '+type);
  }
  step('message_queued',a,{message_id:'one',to:b});
  if (strict) step('message_queued',a,{message_id:'one',to:b});
  step('message_queued',c,{message_id:'two',to:b});
  if (canvas.querySelectorAll('.queued').length!==2) throw Error('Missing queue');
  step('message_delivered',b,{message_ids:['one','two']});
  if (canvas.querySelector('.queued') || canvas.querySelectorAll('.live').length!==1)
    throw Error('Delivery failed');
  step('tool_call',b,{tool_name:'test-tool',tool_call_id:'id'});
  step('tool_call_update',b,{tool_status:'completed',tool_call_id:'other'});
  if (!canvas.textContent.includes('test-tool')) throw Error('Wrong tool update');
  step('turn_cancelled_or_failed',b);
  if (canvas.querySelector('.live') || canvas.textContent.includes('test-tool'))
    throw Error('Turn not cleared');
  step('message_queued',ids[5],{message_id:'return',to:a});
  step('message_queued',a,{message_id:'skip',to:ids[5]});
  const boxes = [...canvas.querySelectorAll('text.count,.frame')].map(n=>n.getBoundingClientRect());
  if (boxes.some((r,i)=>boxes.slice(i+1).some(s=>r.left<s.right && s.left<r.right &&
    r.top<s.bottom && s.top<r.bottom))) throw Error('Overlapping graph labels');
  canvas.querySelector('[data-agent="'+b+'"]').focus();
  team.adjacency[a].reverse();
  paint();
  if (document.activeElement.dataset.agent!==b) throw Error('Focus moved');
  step('message_delivered',a,{message_ids:['return']});
  step('message_delivered',ids[5],{message_ids:['skip']});
  step('turn_completed',a);
  step('turn_completed',ids[5]);
  const summary = new GraphSummary();
  for (const event of events) summary.append(event);
  if (summary.outstanding.size || summary.pending.size || summary.tools.size || summary.context.size)
    throw Error('Retained transient state');
  // Complete requests in reverse order after an A → B → A selection.
  const fetch = window.fetch;
  const requests = [];
  const signals = [];
  window.fetch = (_, options) => {
    signals.push(options?.signal);
    return new Promise(resolve => requests.push(value=>resolve(Response.json(value))));
  };
  async function select(action, key, values, response) {
    for (const value of values) {
      const button = document.createElement('button');
      button.dataset.action = action;
      button.dataset[key] = value;
      document.body.append(button);
      button.click();
      button.remove();
    }
    if (requests.length !== values.length) throw Error('Missing requests for '+action);
    while (requests.length) {
      requests.pop()(response(values[requests.length],requests.length));
      await new Promise(resolve=>setTimeout(resolve,0));
    }
  }
  try {
    await select('select-run','id',[run.id,'other',run.id],
      (id,i)=>({...run,id,goal:'version-'+i,events:[],artifacts:[]}));
    if (strict && (!signals[0]?.aborted || !signals[1]?.aborted || signals[2]?.aborted !== false))
      throw Error('Incorrect selection cancellation');
    if (state.activeRun.goal !== 'version-2') throw Error('Stale run');
    await select('select-artifact','name',['a.md','b.md','a.md'],
      (name,i)=>({name,content:'version-'+i}));
    if (state.selectedArtifact.content !== 'version-2') throw Error('Stale artifact');
    if (strict) {
      const create = document.createElement('button');
      create.dataset.action = 'new-run';
      document.body.append(create);
      create.click();
      create.remove();
      if (!signals[2].aborted || !state.creatingRun) throw Error('Session survived new-run');
    }
  } finally {
    window.fetch = fetch;
  }
}"""


def navigate(page):
    sizes = {}
    for mode in ("split", "graph"):
        page.locator(f"button[data-mode={mode}]").click()
        canvas = page.locator(f".run-cockpit.{mode} .canvas")
        assert canvas.locator(".node").count() == 25
        sizes[mode] = canvas.locator(".t-role").first.evaluate(
            "n => parseFloat(getComputedStyle(n).fontSize) * n.getScreenCTM().a")
    canvas.locator(".node[data-agent=worker_24]").click()
    page.wait_for_selector(".run-cockpit.split .team-history")
    page.locator('button[data-action=filter-agent][data-agent=all]').click()
    page.wait_for_selector(".team-history", state="detached")
    return sizes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--harness-bin", type=Path, default=Path("./bin/harness"))
    parser.add_argument("--strict", action="store_true", help="Require readable roles and usable nodes")
    parser.add_argument("--screenshots", type=Path)
    args = parser.parse_args()
    ensure_playwright_env()
    from playwright.sync_api import sync_playwright

    with tempfile.TemporaryDirectory(prefix="harness-scale-") as tmp, sync_playwright() as pw:
        proc, _, url = start_mocked_daemon(args.harness_bin.resolve(), Path(tmp))
        try:
            count = seed(Path(tmp))
            browser = pw.chromium.launch()
            for width, height in [(1440, 900), (1180, 780)]:
                for theme in ("light", "dark"):
                    page = browser.new_page(viewport=dict(width=width, height=height))
                    errors = []
                    page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
                    page.on("response", lambda r: errors.append(r.status) if r.status >= 400 else None)
                    switching_runs = False

                    def failed(request):
                        # CHECK deliberately closes the EventSource on run selection.
                        if (switching_runs and request.resource_type == "eventsource"
                                and request.failure == "net::ERR_ABORTED"):
                            return
                        errors.append((request.url, request.failure))

                    page.on("requestfailed", failed)
                    page.on("pageerror", lambda e: errors.append(str(e)))
                    page.add_init_script(f"localStorage.setItem('harness.theme','{theme}')")
                    page.goto(url, wait_until="domcontentloaded")
                    page.wait_for_selector(".canvas .node")
                    page.wait_for_timeout(500)
                    sizes = navigate(page)
                    result = page.evaluate(MEASURE)
                    result["roomRolePx"] = sizes
                    session = page.context.new_cdp_session(page)
                    session.send("HeapProfiler.collectGarbage")
                    result["heapBytes"] = session.send("Runtime.getHeapUsage")["usedSize"]
                    if args.screenshots:
                        page.screenshot(path=args.screenshots / f"scale-{width}-{theme}.png")
                    switching_runs = True
                    page.evaluate(CHECK, args.strict)
                    if args.strict:
                        assert min(result["rolePx"], *sizes.values()) >= 11, result
                        assert min(result["height"], result["initialHeight"]) >= 26, result
                        assert result["centerHits"] == 25 and result["scrollStable"], result
                        assert not result["nodeOverlaps"] and not result["labelOverlaps"], result
                    print(json.dumps(result), flush=True)
                    assert result["theme"] == theme and result["nodes"] == 25 and not errors, errors
                    assert result["history"] == count and result["edges"] == 48
                    page.close()
            browser.close()
        finally:
            proc.terminate()
            proc.wait(timeout=10)


if __name__ == "__main__":
    main()

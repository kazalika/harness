"""Chromium regression test for Team Room snapshots, streaming and scroll follow."""
import argparse
import json
import sys
import tempfile
import time
from pathlib import Path
from urllib.parse import urlsplit

sys.dont_write_bytecode = True
from ui_stress_bench import ensure_playwright_env, start_mocked_daemon, stamp_run, write_json, write_jsonl

RUN = "run_stream_bench"
PATH = "/api/runs/" + RUN
AGENTS = [f"agent{i}" for i in range(7)]
FEED = "#run-feed-stream"


def seed(home):
    folder = home / "state" / "runs" / RUN
    record = {
        "id": RUN, "team_id": "stream", "goal": "Streaming benchmark", "status": "running",
        "entry_agent_id": AGENTS[0], "agents": {
            a: {"agent_id": a, "model": f"Model {i}", "status": "thinking"}
            for i, a in enumerate(AGENTS)
        },
    }
    events = []

    def add(kind, **payload):
        events.append(dict(seq=len(events)+1, type=kind, agent_id=agent, payload=payload))

    for turn in range(8):
        for agent in AGENTS:
            add("turn_started")
            for _ in range(38):
                add("thought_delta", text="thinking ")
            add("tool_call", tool_call_id="read", tool_name="read")
            add("tool_call_update", tool_call_id="read", tool_status="completed")
            for _ in range(38):
                add("text_delta", text="answer ")
            add("turn_completed", text=f"Answer {turn}", usage={"total_tokens": 50})
    # Keep enough visible cards and an agent0 tool disclosure inside the default
    # 500-event tail window so jump-to-bottom and per-agent log checks stay valid.
    for i in range(14):
        agent = AGENTS[i % len(AGENTS)]
        add("message_queued", message_id=f"sync_{i}", to=AGENTS[(i + 1) % len(AGENTS)],
            summary=f"Checkpoint {i}: verified layout and stream order.", **{"from": agent})
    agent = AGENTS[0]
    add("turn_started")
    add("tool_call", tool_call_id="read_tail", tool_name="read")
    add("tool_call_update", tool_call_id="read_tail", tool_status="completed")
    add("turn_completed", text="Tail checkpoint ready", usage={"total_tokens": 25})
    add("agent_asked_user", question="Ready?")
    stamp_run(record, events)
    write_json(folder / "run.json", record)
    write_jsonl(folder / "events.jsonl", events)
    return len(events)


def check_jump(page):
    feed = page.locator(FEED)
    jump = page.locator(FEED + " + .jump-end button")
    assert feed.evaluate("""async f => {
        const {attachFeed} = await import('/static/views/stream.js');
        const jump = f.nextElementSibling;
        attachFeed(f,f.dataset.feedScope);
        return jump === f.nextElementSibling && f.parentElement.querySelectorAll('.jump-end').length === 1;
    }""")
    assert jump.count() == 1 and jump.is_hidden()
    feed.evaluate("f => f.dispatchEvent(new WheelEvent('wheel', {deltaY:-0.5}))")
    assert jump.is_hidden()

    def scroll(distance):
        feed.evaluate("""async (f,d) => {
          f.scrollTop = f.scrollHeight - f.clientHeight - d;
          await new Promise(resolve => requestAnimationFrame(()=>requestAnimationFrame(resolve)));
        }""", distance)

    threshold = feed.evaluate("f => Math.max(240, Math.round(f.clientHeight * 0.5))")
    for distance in (0, 32, 33, 100):
        scroll(distance)
        following = feed.evaluate("async f => (await import('/static/views/stream.js')).isFollowing(f)")
        assert following == (distance <= 32)
    assert jump.is_hidden()
    scroll(threshold - 1)
    assert jump.is_hidden()
    scroll(threshold + 1)
    assert jump.is_visible()
    clearance = feed.evaluate("""f => f.nextElementSibling.firstElementChild.getBoundingClientRect().top -
        f.getBoundingClientRect().bottom""")
    assert clearance >= 0, clearance
    jump.click()
    assert jump.is_hidden() and feed.evaluate("f=>f.scrollHeight-f.clientHeight-f.scrollTop <= 1")
    scroll(threshold + 10)
    assert jump.is_visible()
    scroll(0)
    assert jump.is_hidden()


def exercise(page, url, count):
    errors, details, cursors = [], [], []
    page.on("pageerror", lambda err: errors.append(str(err)))
    page.on("request", lambda req: details.append(time.monotonic()) if urlsplit(req.url).path == PATH else None)
    seq = count
    phase = "idle"
    marker_sent = False

    # Short native EventSource responses exercise automatic reconnects and
    # duplicate delivery without starting any real backend or model.
    def batch(route):
        nonlocal seq, marker_sent
        cursors.append(urlsplit(route.request.url).query)
        lines = ["retry: 40\n\n"]
        if phase != "idle":
            for agent in AGENTS:
                for kind in ("tool_call", "tool_call_update", "thought_delta"):
                    seq += 1
                    payload = dict(tool_call_id=str(seq if kind == "tool_call" else seq-1),
                                   tool_name="probe", tool_status="running", text="live ")
                    event = dict(seq=seq, type=kind, agent_id=agent, payload=payload)
                    lines.append(f"id: {seq}\ndata: {json.dumps(event)}\n\n")
            if phase == "status":
                seq += 1
                event = dict(seq=seq, type="turn_started", agent_id=AGENTS[-1], payload={})
                lines.append(f"id: {seq}\ndata: {json.dumps(event)}\n\n")
                if not marker_sent:
                    seq += 1
                    event = dict(seq=seq, type="message_queued", agent_id=AGENTS[1],
                                 payload={"to": AGENTS[2], "summary": "Live marker"})
                    lines.append(f"id: {seq}\ndata: {json.dumps(event)}\n\n")
                    marker_sent = True
            lines.append(lines[-1])
        route.fulfill(content_type="text/event-stream", body="".join(lines))

    page.route("**" + PATH + "/events?*", batch)
    page.set_default_timeout(5000)
    start = time.monotonic()
    page.goto(url, wait_until="domcontentloaded")
    page.wait_for_selector(".ask-reply-input")
    elapsed = round(1000 * (time.monotonic() - start))
    assert elapsed < 2000, elapsed
    assert page.locator(".canvas .node").count() == 7
    role_px = page.locator(".canvas .node .t-role").evaluate_all("""roles =>
        Math.min(...roles.map(r => parseFloat(getComputedStyle(r).fontSize)*r.getScreenCTM().a))""")
    assert role_px >= 11, role_px
    metrics = page.locator('[data-action="room-metrics"]')
    metrics.click()
    assert page.locator(".role-metrics tbody tr").count() == 7
    metrics.click()
    assert not page.locator(".role-metrics").count()
    assert len(details) == 1 and cursors[0] == f"after_seq={count}", (details, cursors)
    assert page.locator(".ledger-nav .ledger-label").all_text_contents() == ["Чаты", "Запуски"]
    assert page.locator(".ledger-nav .ledger-count").all_text_contents() == ["0", "1"]
    for action in ("new-chat", "new-run"):
        assert page.locator(f".ledger-nav .ledger-add[data-action={action}]").is_visible()
    check_jump(page)
    page.fill(".ask-reply-input", "reply draft")
    page.fill("#run-msg-input", "composer draft")
    page.evaluate("""() => {
      window.nodes = [...document.querySelectorAll('.run-header, .run-header button, .node, #run-feed-stream, #form-send-run-msg, .ask-reply-input')];
      const f = document.querySelector('#run-feed-stream');
      f.scrollTop -= 100;
      window.topBefore = f.scrollTop;
    }""")
    phase = "tools"
    page.locator(".canvas .node").filter(has_text="probe").first.wait_for()
    page.wait_for_timeout(350)
    assert len(details) == 1, details
    phase = "status"
    page.wait_for_timeout(850)
    assert 2 <= len(details) <= 6, details
    assert all(b-a >= 0.18 for a, b in zip(details, details[1:])), details
    assert page.evaluate("nodes.every(n=>n.isConnected)")
    assert page.locator(FEED).get_by_text("Live marker", exact=True).count() == 1
    assert page.locator(FEED).evaluate("f=>f.scrollTop===topBefore")
    assert page.input_value(".ask-reply-input") == "reply draft"
    assert page.input_value("#run-msg-input") == "composer draft"
    metrics.click(delay=250)
    assert page.locator(".role-metrics").is_visible()
    for mode in ("stream", "graph"):
        page.locator(f'button[data-mode={mode}]').click(delay=120)
        assert page.locator(f".run-cockpit.{mode}").count() == 1
    page.locator('.node[data-agent=agent0]').click(delay=250)
    assert page.locator(".run-cockpit.split .team-history").count() == 1
    assert page.locator(".team-history").get_by_text("Live marker", exact=True).count() == 1
    actions = page.locator(FEED + " details.actions").last
    actions.locator(":scope > summary").click()
    page.wait_for_timeout(300)
    assert actions.evaluate("e=>e.open")
    assert not errors, errors
    assert seq > count + 100
    return dict(history=count, open_ms=elapsed, initial_gets=1, live_events=seq-count,
                status_gets=len(details)-1, passed_all=True)


def main():
    ensure_playwright_env()
    from playwright.sync_api import sync_playwright
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--harness-bin", type=Path, default=Path("./bin/harness"))
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="harness-stream-") as tmp, sync_playwright() as pw:
        proc, _, url = start_mocked_daemon(args.harness_bin.resolve(), Path(tmp))
        try:
            count = seed(Path(tmp))
            browser = pw.chromium.launch()
            page = browser.new_page(viewport={"width": 1440, "height": 900})
            print(json.dumps(exercise(page, url, count)))
            browser.close()
        finally:
            proc.terminate()
            proc.wait(timeout=10)


if __name__ == "__main__":
    main()

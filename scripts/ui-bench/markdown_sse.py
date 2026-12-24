"""uv run --with playwright python scripts/ui-bench/markdown_sse.py /path/to/harness"""
import sys
import tempfile
from pathlib import Path

from playwright.sync_api import sync_playwright

sys.dont_write_bytecode = True
from harness_demo_harness import (
    DEMO_CHAT_ID, attach_runtime_listeners, seed_demo_state, start_temp_daemon, stop_temp_daemon,
)


def check_chat(page, url):
    errors = {"console": [], "pageerrors": [], "http_errors": []}
    attach_runtime_listeners(page, errors)
    # Inject deterministic events into the application's actual EventSource listener.
    page.add_init_script("""
      window.EventSource = class extends EventSource {
        constructor(url) {
          super(url);
          if (url.includes('/chats/')) window.chatSource = this;
        }
      };
      window.sendEvent = ([seq, type, text]) => chatSource.dispatchEvent(
        new MessageEvent('message', {data: JSON.stringify({seq, type, payload: {text}})}));
    """)
    page.goto(url)
    page.wait_for_selector("#sidebar-list .nav-item")
    page.click("[data-action=new-chat]")
    page.click(f".entry[data-action=select-chat][data-id='{DEMO_CHAT_ID}']")
    page.wait_for_selector("#chat-stream .perm-card")
    source = "\n```mermaid\ngraph LR\nA-->B\n```\n\n```go\n" + "line\n" * 31 + "```\n"
    page.evaluate("sendEvent", [1001, "text_delta", source])
    chart = page.wait_for_selector("#chat-stream .md-mermaid-stage svg")
    page.click("#chat-stream [data-action=md-view]")
    page.click("#chat-stream .md-folded [data-action=md-fold]")
    suffix = "\nДополнение."
    for seq, kind, text in [(1002, "text_delta", suffix), (1003, "assistant_message", source + suffix)]:
        page.evaluate("sendEvent", [seq, kind, text])
        page.wait_for_selector("#chat-stream .md-body p:text('Дополнение.')")
        if kind == "assistant_message":
            page.wait_for_selector("#chat-stream .msg-card:has(.md-mermaid) .badge-thinking", state="detached")
        assert chart.evaluate("el => el === document.querySelector('#chat-stream .md-mermaid-stage svg')"), kind
        assert page.locator("#chat-stream .md-mermaid pre").is_visible(), kind
        assert page.locator("#chat-stream [data-action=md-fold]").get_attribute("aria-expanded") == "true", kind
    assert not any(errors.values()), errors


with tempfile.TemporaryDirectory() as home, sync_playwright() as driver:
    proc, port, token, _ = start_temp_daemon(Path(sys.argv[1]).resolve(), Path(home))
    try:
        seed_demo_state(Path(home))
        browser = driver.chromium.launch()
        check_chat(browser.new_page(viewport={"width": 1440, "height": 900}),
                   f"http://127.0.0.1:{port}/auth/bootstrap?token={token}")
        browser.close()
    finally:
        stop_temp_daemon(proc)

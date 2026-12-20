#!/usr/bin/env python3
"""
browser_mcp.py — Compact self-contained JSON-RPC 2.0 stdio MCP server for interactive headless Chromium
inspection via Python + Playwright (`uv run --quiet --with playwright python3 .../browser_mcp.py`).

Exposes 5 tools:
  - browser_open(url, width=1440, height=900)
  - browser_click(selector)
  - browser_fill(selector, value)
  - browser_resize(width, height)
  - browser_screenshot(path) -> captures PNG + returns live DOM layout geometry anomalies
"""

from __future__ import annotations

import json
import os
import shutil
import sys
import time
from pathlib import Path
from typing import Any, Dict, List, Optional

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))


def _ensure_playwright() -> None:
    try:
        import playwright  # noqa: F401
        return
    except ImportError:
        pass
    if os.environ.get("HARNESS_UI_UV_REEXEC") == "1":
        sys.stderr.write("browser_mcp: playwright package missing after uv re-exec\n")
        sys.exit(2)
    uv_bin = shutil.which("uv") or str(Path.home() / ".local" / "bin" / "uv")
    if not Path(uv_bin).is_file():
        sys.stderr.write("browser_mcp: playwright not installed and uv binary not found\n")
        sys.exit(2)
    env = dict(os.environ, HARNESS_UI_UV_REEXEC="1")
    os.execve(uv_bin, [uv_bin, "run", "--quiet", "--with", "playwright", "python3", str(Path(__file__).resolve()), *sys.argv[1:]], env)


_ensure_playwright()

from playwright.sync_api import sync_playwright  # noqa: E402

try:
    from inspect_ui import LAYOUT_AUDIT_JS
except ImportError:
    LAYOUT_AUDIT_JS = "() => ({ title: document.title, url: location.href, viewport: { width: innerWidth, height: innerHeight }, issues: [] })"

INTERACTIVE_SCAN_JS = r"""
() => {
  const out = [];
  const els = document.querySelectorAll('button, a[href], select, input:not([type="hidden"]), textarea, [data-action], [data-nav]');
  for (const el of els) {
    const r = el.getBoundingClientRect();
    if (r.width <= 0.5 || r.height <= 0.5) continue;
    const cs = getComputedStyle(el);
    if (cs.display === 'none' || cs.visibility === 'hidden' || parseFloat(cs.opacity || '1') <= 0.05) continue;
    const tag = el.tagName.toLowerCase();
    let sel = tag;
    if (el.id) sel = `${tag}#${el.id}`;
    else if (el.getAttribute('data-action')) sel = `${tag}[data-action="${el.getAttribute('data-action')}"]`;
    else if (el.getAttribute('data-nav')) sel = `${tag}[data-nav="${el.getAttribute('data-nav')}"]`;
    else if (el.name) sel = `${tag}[name="${el.name}"]`;
    else if (el.classList.length) sel = `${tag}.${Array.from(el.classList).slice(0, 2).join('.')}`;
    const txt = String(el.innerText || el.value || el.getAttribute('placeholder') || el.getAttribute('title') || '')
      .replace(/\s+/g, ' ').trim().slice(0, 48);
    out.push({ selector: sel, text: txt, tag, rect: `${Math.round(r.width)}x${Math.round(r.height)}@${Math.round(r.left)},${Math.round(r.top)}` });
    if (out.length >= 60) break;
  }
  return out;
}
"""

TOOLS_SCHEMA: List[Dict[str, Any]] = [
    {
        "name": "browser_open",
        "description": "Open a URL in headless Chromium at the given viewport and return title, interactive elements, and console/HTTP errors.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "url": {"type": "string", "description": "HTTP/HTTPS URL to open"},
                "width": {"type": "integer", "default": 1440},
                "height": {"type": "integer", "default": 900},
            },
            "required": ["url"],
        },
    },
    {
        "name": "browser_click",
        "description": "Click an element matching a CSS/Playwright selector on the active page.",
        "inputSchema": {
            "type": "object",
            "properties": {"selector": {"type": "string", "description": "CSS or Playwright selector"}},
            "required": ["selector"],
        },
    },
    {
        "name": "browser_fill",
        "description": "Fill an input/textarea or select option matching selector with value.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "selector": {"type": "string"},
                "value": {"type": "string"},
            },
            "required": ["selector", "value"],
        },
    },
    {
        "name": "browser_resize",
        "description": "Resize the active browser viewport to width x height pixels.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "width": {"type": "integer"},
                "height": {"type": "integer"},
            },
            "required": ["width", "height"],
        },
    },
    {
        "name": "browser_screenshot",
        "description": "Capture a PNG screenshot to path (inspect it with view_image / read_file) and return DOM layout geometry anomalies.",
        "inputSchema": {
            "type": "object",
            "properties": {"path": {"type": "string", "description": "Output .png file path"}},
            "required": ["path"],
        },
    },
]


class BrowserSession:
    def __init__(self) -> None:
        self._pw: Any = None
        self._browser: Any = None
        self._context: Any = None
        self.page: Any = None
        self.errors: List[str] = []

    def ensure_page(self, width: int = 1440, height: int = 900) -> Any:
        if self._pw is None:
            self._pw = sync_playwright().start()
            self._browser = self._pw.chromium.launch(headless=True)
        if self.page is None:
            self._context = self._browser.new_context(viewport={"width": width, "height": height}, device_scale_factor=1)
            self.page = self._context.new_page()
            self.page.on("console", lambda m: self.errors.append(f"console.{m.type}: {m.text}") if m.type in ("error", "warning") else None)
            self.page.on("pageerror", lambda e: self.errors.append(f"pageerror: {e}"))
            self.page.on("response", lambda r: self.errors.append(f"HTTP {r.status}: {r.url}") if r.status >= 400 else None)
        return self.page

    def drain_errors(self) -> List[str]:
        errs = list(self.errors)
        self.errors.clear()
        return errs

    def close(self) -> None:
        for obj in (self._context, self._browser, self._pw):
            if obj is not None:
                try:
                    obj.close() if hasattr(obj, "close") else obj.stop()
                except Exception:
                    pass


def handle_tool_call(sess: BrowserSession, name: str, args: Dict[str, Any]) -> Dict[str, Any]:
    if name == "browser_open":
        w, h = int(args.get("width", 1440)), int(args.get("height", 900))
        page = sess.ensure_page(w, h)
        page.set_viewport_size({"width": w, "height": h})
        sess.drain_errors()
        page.goto(str(args["url"]), wait_until="domcontentloaded", timeout=20000)
        time.sleep(0.35)
        payload = {
            "title": page.title(),
            "url": page.url,
            "viewport": f"{w}x{h}",
            "interactive_elements": page.evaluate(INTERACTIVE_SCAN_JS),
            "console_and_http_errors": sess.drain_errors(),
        }
    elif name == "browser_click":
        page = sess.ensure_page()
        page.click(str(args["selector"]), timeout=10000)
        time.sleep(0.25)
        payload = {"clicked": args["selector"], "title": page.title(), "url": page.url, "errors": sess.drain_errors()}
    elif name == "browser_fill":
        page = sess.ensure_page()
        sel, val = str(args["selector"]), str(args["value"])
        tag = page.eval_on_selector(sel, "el => el.tagName.toLowerCase()")
        if tag == "select":
            page.select_option(sel, val, timeout=10000)
        else:
            page.fill(sel, val, timeout=10000)
        payload = {"filled": sel, "value": val, "errors": sess.drain_errors()}
    elif name == "browser_resize":
        w, h = int(args["width"]), int(args["height"])
        page = sess.ensure_page(w, h)
        page.set_viewport_size({"width": w, "height": h})
        time.sleep(0.2)
        payload = {"viewport": f"{w}x{h}", "url": page.url}
    elif name == "browser_screenshot":
        page = sess.ensure_page()
        out_path = Path(str(args["path"])).expanduser().resolve()
        out_path.parent.mkdir(parents=True, exist_ok=True)
        page.screenshot(path=str(out_path), full_page=False)
        audit = page.evaluate(LAYOUT_AUDIT_JS)
        payload = {
            "screenshot_path": str(out_path),
            "agent_reminder": "Open screenshot_path with view_image / read_file to inspect visual aesthetics and layout!",
            "viewport": audit.get("viewport"),
            "layout_issues_count": len(audit.get("issues", [])),
            "layout_issues": audit.get("issues", []),
            "console_and_http_errors": sess.drain_errors(),
        }
    else:
        raise ValueError(f"Unknown tool: {name}")

    return {"content": [{"type": "text", "text": json.dumps(payload, indent=2, ensure_ascii=False)}]}


def serve_stdio() -> int:
    sess = BrowserSession()
    try:
        while True:
            line = sys.stdin.buffer.readline()
            if not line:
                break
            use_headers = False
            if line.lower().startswith(b"content-length:"):
                use_headers = True
                length = int(line.split(b":", 1)[1].strip())
                while sys.stdin.buffer.readline().strip():
                    pass
                raw = sys.stdin.buffer.read(length)
            else:
                raw = line.strip()
                if not raw:
                    continue

            req = json.loads(raw.decode("utf-8"))
            method = req.get("method", "")
            req_id: Optional[Any] = req.get("id")

            if req_id is None:
                continue  # JSON-RPC notification (e.g. notifications/initialized)

            resp: Dict[str, Any] = {"jsonrpc": "2.0", "id": req_id}
            try:
                if method == "initialize":
                    client_ver = (req.get("params") or {}).get("protocolVersion") or "2024-11-05"
                    resp["result"] = {
                        "protocolVersion": client_ver,
                        "capabilities": {"tools": {}},
                        "serverInfo": {"name": "harness-browser-mcp", "version": "1.0.0"},
                    }
                elif method == "ping":
                    resp["result"] = {}
                elif method == "tools/list":
                    resp["result"] = {"tools": TOOLS_SCHEMA}
                elif method == "tools/call":
                    params = req.get("params") or {}
                    resp["result"] = handle_tool_call(sess, params.get("name", ""), params.get("arguments") or {})
                else:
                    resp["error"] = {"code": -32601, "message": f"Method not found: {method}"}
            except Exception as exc:
                if method == "tools/call":
                    resp["result"] = {"isError": True, "content": [{"type": "text", "text": f"Browser error: {exc}"}]}
                else:
                    resp["error"] = {"code": -32000, "message": str(exc)}

            encoded = json.dumps(resp, ensure_ascii=False).encode("utf-8")
            if use_headers:
                sys.stdout.buffer.write(f"Content-Length: {len(encoded)}\r\n\r\n".encode("ascii") + encoded)
            else:
                sys.stdout.buffer.write(encoded + b"\n")
            sys.stdout.buffer.flush()
    finally:
        sess.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(serve_stdio())

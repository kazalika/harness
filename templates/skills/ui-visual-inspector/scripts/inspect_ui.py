#!/usr/bin/env python3
"""
inspect_ui.py — Universal visual & DOM-geometry inspector for any Web UI.

Runs headless Chromium via Playwright (automatically re-executing via `uv run --with playwright`
if `playwright` is not already imported in the active Python environment), captures viewport and
full-page PNG screenshots across one or more viewports, records console/page/HTTP errors, and
executes an in-page JavaScript layout geometry audit (`layout-audit`) catching pixel defects
that LLMs frequently miss at a glance:
  1. row_height_mismatch / row_alignment_mismatch (misaligned buttons/selects/inputs in flex rows)
  2. element_overlap (intersecting sibling interactive elements)
  3. horizontal_overflow / text_clipping (page/card overflow, clipped text without ellipsis, cramped panes)
  4. tiny_touch_target (clickable controls smaller than 22x22 px)
  5. console_and_network_errors (JS exceptions, console errors/warnings, HTTP 4xx/5xx)
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import sys
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Dict, List, Tuple


def ensure_playwright_env() -> None:
    """Fallback to `uv run --with playwright` if playwright is not in current Python sys.path."""
    try:
        import playwright  # noqa: F401
        return
    except ImportError:
        pass

    if os.environ.get("HARNESS_UI_UV_REEXEC") == "1":
        sys.stderr.write(
            "Error: Python package 'playwright' is not installed even after uv re-exec.\n"
            "Run via: uv run --with playwright python3 <script> ...\n"
        )
        sys.exit(2)

    env = dict(os.environ)
    env["HARNESS_UI_UV_REEXEC"] = "1"
    entry_script = str(Path(sys.argv[0]).resolve())

    # Prefer local pre-installed uv tool venv for 100% offline zero-network startup
    local_pw_py = Path.home() / ".local" / "share" / "uv" / "tools" / "playwright" / "bin" / "python"
    if local_pw_py.is_file() and os.access(local_pw_py, os.X_OK):
        os.execve(str(local_pw_py), [str(local_pw_py), entry_script, *sys.argv[1:]], env)

    uv_bin = shutil.which("uv")
    if not uv_bin:
        candidate = Path.home() / ".local" / "bin" / "uv"
        if candidate.is_file() and os.access(candidate, os.X_OK):
            uv_bin = str(candidate)

    if not uv_bin:
        sys.stderr.write(
            "Error: 'playwright' is not installed in Python and 'uv' was not found in PATH.\n"
            "Install uv or run with a Python environment containing playwright.\n"
        )
        sys.exit(2)

    os.execve(
        uv_bin,
        [uv_bin, "run", "--quiet", "--with", "playwright", "python3", entry_script, *sys.argv[1:]],
        env,
    )


LAYOUT_AUDIT_JS = r"""
() => {
  const issues = [];
  const seenKeys = new Set();

  function addIssue(type, severity, selector, message, details = {}) {
    const key = `${type}|${selector}|${message}`;
    if (seenKeys.has(key)) return;
    seenKeys.add(key);
    issues.push({ type, severity, selector, message, details });
  }

  function round1(n) {
    return Math.round(n * 10) / 10;
  }

  function cleanText(raw, maxLen = 30) {
    const s = String(raw || '').replace(/\s+/g, ' ').trim();
    if (!s) return '';
    return s.length > maxLen ? s.slice(0, maxLen - 1) + '…' : s;
  }

  function elementLabel(el) {
    const tag = el.tagName.toLowerCase();
    if (tag === 'select') {
      const opt = el.options && el.selectedIndex >= 0 ? el.options[el.selectedIndex] : null;
      return cleanText(opt ? opt.text : el.value);
    }
    if (tag === 'input' || tag === 'textarea') {
      return cleanText(el.value || el.getAttribute('placeholder') || el.getAttribute('name') || '');
    }
    return cleanText(el.innerText || el.textContent || el.getAttribute('title') || el.getAttribute('aria-label') || '');
  }

  function selectorFor(el) {
    const tag = el.tagName.toLowerCase();
    if (el.id) {
      return `${tag}#${el.id}`;
    }
    const action = el.getAttribute('data-action');
    const nav = el.getAttribute('data-nav');
    const classes = Array.from(el.classList || [])
      .filter((c) => c && c !== 'active' && c !== 'hidden')
      .slice(0, 2);
    let sel = tag + (classes.length ? '.' + classes.join('.') : '');
    if (action) sel += `[data-action="${action}"]`;
    else if (nav) sel += `[data-nav="${nav}"]`;
    return sel;
  }

  function describeEl(el) {
    const sel = selectorFor(el);
    const lbl = elementLabel(el);
    return lbl ? `${sel} "${lbl}"` : sel;
  }

  function isVisible(el) {
    if (!el || !(el instanceof Element)) return false;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0.5 || rect.height <= 0.5) return false;
    let cur = el;
    while (cur && cur instanceof Element) {
      const cs = window.getComputedStyle(cur);
      if (cs.display === 'none' || cs.visibility === 'hidden' || parseFloat(cs.opacity || '1') <= 0.05) {
        return false;
      }
      cur = cur.parentElement;
    }
    return true;
  }

  const ROW_CTRL_SEL = 'button, select, input:not([type="checkbox"]):not([type="radio"]):not([type="hidden"]), textarea, .btn, a.btn, .top-tab';
  const OVERLAP_SEL = 'button, input:not([type="hidden"]), select, textarea, a, .btn, .badge, .quota-pill, .artifact-chip';
  const CLIP_SEL = 'button, .btn, .top-tab, .badge, h1, h2, h3, h4';
  const TOUCH_SEL = 'button, input:not([type="checkbox"]):not([type="radio"]):not([type="hidden"]), select, .btn, a.btn, .btn-icon';

  // 1. Global & structural horizontal overflow
  const vw = window.innerWidth;
  const vh = window.innerHeight;
  const docScrollW = document.documentElement.scrollWidth;
  if (docScrollW > vw + 2) {
    addIssue(
      'horizontal_overflow',
      'major',
      'document.documentElement',
      `Document horizontal scroll detected: scrollWidth=${docScrollW}px exceeds viewport width=${vw}px (+${docScrollW - vw}px)`,
      { scroll_width: docScrollW, viewport_width: vw }
    );
  }

  const structuralContainers = document.querySelectorAll(
    '.topbar, .chat-header, .run-header, .feed-filter-banner, .feed-pane, .perm-card, .feed-event, .agent-card, .nav-item, .artifact-viewer-toolbar, .library-card-hdr, .run-composer'
  );
  for (const box of structuralContainers) {
    if (!isVisible(box)) continue;
    const cs = window.getComputedStyle(box);
    if (cs.overflowX === 'auto' || cs.overflowX === 'scroll') continue;
    const rect = box.getBoundingClientRect();
    if (box.scrollWidth > box.clientWidth + 3) {
      addIssue(
        'horizontal_overflow',
        'major',
        selectorFor(box),
        `Container ${selectorFor(box)} overflows horizontally: scrollWidth=${box.scrollWidth}px > clientWidth=${box.clientWidth}px`,
        { scroll_width: box.scrollWidth, client_width: box.clientWidth }
      );
    }
    const innerControls = box.querySelectorAll('button, select, input, .btn, a.btn, .badge');
    for (const ctrl of innerControls) {
      if (!isVisible(ctrl)) continue;
      // Skip if inside an intentionally scrollable child pre/code/table wrapper
      let insideScrollable = false;
      let p = ctrl.parentElement;
      while (p && p !== box) {
        const pcs = window.getComputedStyle(p);
        if (pcs.overflowX === 'auto' || pcs.overflowX === 'scroll') {
          insideScrollable = true;
          break;
        }
        p = p.parentElement;
      }
      if (insideScrollable) continue;
      const cr = ctrl.getBoundingClientRect();
      if (cr.right > rect.right + 3 || cr.left < rect.left - 3) {
        addIssue(
          'horizontal_overflow',
          'major',
          `${selectorFor(box)} > ${selectorFor(ctrl)}`,
          `Control ${describeEl(ctrl)} (right=${round1(cr.right)}px) protrudes outside ${selectorFor(box)} (right=${round1(rect.right)}px)`,
          { control_right: round1(cr.right), container_right: round1(rect.right) }
        );
      }
    }
  }

  // Check severely cramped primary column in multi-column cockpits on laptop/desktop viewports
  if (vw >= 1024) {
    const feedPane = document.querySelector('.feed-pane');
    if (feedPane && isVisible(feedPane)) {
      const fr = feedPane.getBoundingClientRect();
      if (fr.width < 340) {
        addIssue(
          'horizontal_overflow',
          'major',
          '.run-cockpit > .feed-pane',
          `Primary center column .feed-pane is cramped at width=${round1(fr.width)}px on ${vw}px viewport (< 340px readable threshold; fixed sidebars consume ${round1(vw - fr.width)}px)`,
          { feed_width_px: round1(fr.width), viewport_width: vw }
        );
      }
    }
  }

  // 2. Row height & vertical-center alignment mismatch in horizontal flex containers
  const allElements = document.querySelectorAll('*');
  for (const container of allElements) {
    if (!isVisible(container)) continue;
    const cs = window.getComputedStyle(container);
    if (cs.display !== 'flex' && cs.display !== 'inline-flex') continue;
    if (cs.flexDirection !== 'row' && cs.flexDirection !== 'row-reverse') continue;

    const directInteractive = Array.from(container.children)
      .filter((ch) => ch.matches(ROW_CTRL_SEL) && isVisible(ch))
      .map((el) => ({ el, rect: el.getBoundingClientRect() }))
      .sort((a, b) => a.rect.left - b.rect.left);

    if (directInteractive.length < 2) continue;

    // Compare adjacent interactive controls on the same visual row (no flex-wrap line break)
    const checkPair = (a, b) => {
      if (Math.abs(a.rect.top - b.rect.top) >= 12) return;
      if (b.rect.left < a.rect.left) return;
      const hA = a.rect.height;
      const hB = b.rect.height;
      const hDiff = Math.abs(hA - hB);
      if (hDiff > 14) return; // Ignore tall multi-line textarea paired with a submit button

      const cA = a.rect.top + hA / 2;
      const cB = b.rect.top + hB / 2;
      const cDiff = Math.abs(cA - cB);

      if (hDiff >= 2) {
        addIssue(
          'row_height_mismatch',
          'minor',
          selectorFor(container),
          `In ${selectorFor(container)}: ${describeEl(a.el)} height=${round1(hA)}px vs ${describeEl(b.el)} height=${round1(hB)}px (delta=${round1(hDiff)}px, centerY delta=${round1(cDiff)}px)`,
          {
            container: selectorFor(container),
            left_element: describeEl(a.el),
            left_height_px: round1(hA),
            right_element: describeEl(b.el),
            right_height_px: round1(hB),
            height_delta_px: round1(hDiff),
            center_y_delta_px: round1(cDiff),
          }
        );
      } else if (cDiff >= 2) {
        addIssue(
          'row_alignment_mismatch',
          'minor',
          selectorFor(container),
          `In ${selectorFor(container)}: vertical centers misaligned between ${describeEl(a.el)} (centerY=${round1(cA)}px) and ${describeEl(b.el)} (centerY=${round1(cB)}px, delta=${round1(cDiff)}px)`,
          {
            container: selectorFor(container),
            left_element: describeEl(a.el),
            right_element: describeEl(b.el),
            center_y_delta_px: round1(cDiff),
          }
        );
      }
    };

    for (let i = 0; i < directInteractive.length - 1; i++) {
      checkPair(directInteractive[i], directInteractive[i + 1]);
    }

    // Also compare non-textarea toolbar controls in the same row if a textarea sits between them (e.g. select + textarea + button)
    const nonTextarea = directInteractive.filter((x) => x.el.tagName !== 'TEXTAREA');
    if (nonTextarea.length >= 2 && nonTextarea.length < directInteractive.length) {
      for (let i = 0; i < nonTextarea.length - 1; i++) {
        checkPair(nonTextarea[i], nonTextarea[i + 1]);
      }
    }
  }

  // 3. Sibling interactive element overlap (> 2px on both axes)
  for (const parent of allElements) {
    if (!isVisible(parent)) continue;
    const kids = Array.from(parent.children)
      .filter((ch) => ch.matches(OVERLAP_SEL) && isVisible(ch))
      .map((el) => ({ el, rect: el.getBoundingClientRect() }));
    if (kids.length < 2) continue;

    for (let i = 0; i < kids.length; i++) {
      for (let j = i + 1; j < kids.length; j++) {
        const rA = kids[i].rect;
        const rB = kids[j].rect;
        const ox = Math.min(rA.right, rB.right) - Math.max(rA.left, rB.left);
        const oy = Math.min(rA.bottom, rB.bottom) - Math.max(rA.top, rB.top);
        if (ox > 2 && oy > 2) {
          addIssue(
            'element_overlap',
            'major',
            selectorFor(parent),
            `Sibling elements overlap in ${selectorFor(parent)}: ${describeEl(kids[i].el)} overlaps ${describeEl(kids[j].el)} by ${round1(ox)}x${round1(oy)}px`,
            {
              overlap_x_px: round1(ox),
              overlap_y_px: round1(oy),
              element_a: describeEl(kids[i].el),
              element_b: describeEl(kids[j].el),
            }
          );
        }
      }
    }
  }

  // 4. Text clipping without ellipsis & narrow multi-line button breakage
  for (const el of document.querySelectorAll(CLIP_SEL)) {
    if (!isVisible(el)) continue;
    const cs = window.getComputedStyle(el);
    const rect = el.getBoundingClientRect();

    if (
      el.scrollWidth > el.clientWidth + 3 &&
      (cs.overflowX === 'hidden' || cs.overflowX === 'clip') &&
      cs.textOverflow !== 'ellipsis'
    ) {
      addIssue(
        'text_clipping',
        'minor',
        selectorFor(el),
        `${describeEl(el)} clips text horizontally without ellipsis (scrollWidth=${el.scrollWidth}px > clientWidth=${el.clientWidth}px)`,
        { scroll_width: el.scrollWidth, client_width: el.clientWidth }
      );
    }

    if (el.matches('button, .btn, .top-tab, .badge')) {
      const fontSize = parseFloat(cs.fontSize) || 13;
      const lh = parseFloat(cs.lineHeight) || fontSize * 1.3;
      const padY = (parseFloat(cs.paddingTop) || 0) + (parseFloat(cs.paddingBottom) || 0);
      const estLines = Math.round(Math.max(0, rect.height - padY) / lh);
      if (estLines >= 3 && rect.width < 60) {
        addIssue(
          'text_clipping',
          'major',
          selectorFor(el),
          `${describeEl(el)} wraps into ${estLines} narrow lines at width=${round1(rect.width)}px`,
          { estimated_lines: estLines, width_px: round1(rect.width), height_px: round1(rect.height) }
        );
      }
    }
  }

  // 5. Tiny touch / click targets (< 22px width or height)
  for (const el of document.querySelectorAll(TOUCH_SEL)) {
    if (!isVisible(el)) continue;
    const rect = el.getBoundingClientRect();
    if (rect.width < 22 || rect.height < 22) {
      addIssue(
        'tiny_touch_target',
        'minor',
        selectorFor(el),
        `Clickable control ${describeEl(el)} is smaller than 22x22px (${round1(rect.width)}x${round1(rect.height)}px)`,
        { width_px: round1(rect.width), height_px: round1(rect.height) }
      );
    }
  }

  return {
    title: document.title || '',
    url: window.location.href,
    viewport: { width: vw, height: vh },
    document_scroll: {
      width: docScrollW,
      height: document.documentElement.scrollHeight,
    },
    issues,
  };
}
"""


def parse_viewports(raw: str) -> List[Tuple[int, int]]:
    out: List[Tuple[int, int]] = []
    for part in raw.split(","):
        token = part.strip().lower()
        if not token:
            continue
        if "x" not in token:
            raise ValueError(f"Invalid viewport '{part}' (expected WxH, e.g. 1440x900)")
        w_str, h_str = token.split("x", 1)
        w, h = int(w_str), int(h_str)
        if w < 200 or h < 200:
            raise ValueError(f"Viewport too small: {w}x{h}")
        out.append((w, h))
    if not out:
        raise ValueError("At least one viewport is required")
    return out


def attach_runtime_listeners(page: Any, sink: Dict[str, List[Dict[str, Any]]]) -> None:
    def on_console(msg: Any) -> None:
        mtype = msg.type
        if mtype in ("error", "warning"):
            sink["console"].append({"type": mtype, "text": msg.text})

    def on_pageerror(err: Any) -> None:
        sink["pageerrors"].append({"message": str(err)})

    def on_response(resp: Any) -> None:
        if resp.status >= 400:
            sink["http_errors"].append({"status": resp.status, "url": resp.url})

    page.on("console", on_console)
    page.on("pageerror", on_pageerror)
    page.on("response", on_response)


def merge_runtime_errors_into_issues(
    dom_issues: List[Dict[str, Any]],
    sink: Dict[str, List[Dict[str, Any]]],
    ignore_statuses: Tuple[int, ...] = (),
) -> List[Dict[str, Any]]:
    combined = list(dom_issues)
    for pe in sink.get("pageerrors", []):
        combined.append(
            {
                "type": "console_and_network_errors",
                "severity": "blocker",
                "selector": "window.onerror",
                "message": f"Uncaught JS exception: {pe['message']}",
                "details": pe,
            }
        )
    for ce in sink.get("console", []):
        # Skip automatic browser "Failed to load resource" noise if already tracked in http_errors
        if "Failed to load resource" in ce["text"] and sink.get("http_errors"):
            continue
        combined.append(
            {
                "type": "console_and_network_errors",
                "severity": "major" if ce["type"] == "error" else "minor",
                "selector": f"console.{ce['type']}",
                "message": f"Console {ce['type']}: {ce['text']}",
                "details": ce,
            }
        )
    for he in sink.get("http_errors", []):
        if he["status"] in ignore_statuses:
            continue
        combined.append(
            {
                "type": "console_and_network_errors",
                "severity": "major" if he["status"] >= 500 else "minor",
                "selector": "network",
                "message": f"HTTP {he['status']} on {he['url']}",
                "details": he,
            }
        )
    return combined


def count_by_type(issues: List[Dict[str, Any]]) -> Dict[str, int]:
    counts: Dict[str, int] = {}
    for iss in issues:
        t = iss.get("type", "unknown")
        counts[t] = counts.get(t, 0) + 1
    return counts


def render_markdown_summary(report: Dict[str, Any]) -> str:
    lines: List[str] = [
        f"# UI Visual & Geometry Audit Report",
        "",
        f"- **Target URL:** `{report['url']}`",
        f"- **Generated At (UTC):** `{report['generated_at']}`",
        f"- **Total Findings Across Viewports:** **{report['total_issues']}**",
        "",
        "> **Reminder for AI Agents:** Automated DOM geometry catches pixel misalignments and overflows, "
        "but you **MUST** open each generated `.png` screenshot with your image-viewing tool (`view_image` / `read_file`) "
        "to evaluate visual hierarchy, contrast, spacing, typography, and aesthetic polish!",
        "",
    ]

    for vp in report["viewports"]:
        lines.append(f"## Viewport `{vp['label']}` ({len(vp['issues'])} finding(s))")
        lines.append("")
        lines.append(f"- **Viewport Screenshot:** `{vp['viewport_screenshot']}`")
        lines.append(f"- **Full-Page Screenshot:** `{vp['fullpage_screenshot']}`")
        lines.append(
            f"- **Document Scroll Size:** `{vp['document_scroll']['width']}x{vp['document_scroll']['height']}px`"
        )
        lines.append("")
        if not vp["issues"]:
            lines.append("✓ Zero automated DOM geometry, console, or network defects detected.")
            lines.append("")
            continue

        for idx, iss in enumerate(vp["issues"], start=1):
            lines.append(
                f"{idx}. **[{iss['type']}]** (`{iss['severity']}`) `{iss['selector']}` — {iss['message']}"
            )
        lines.append("")

    return "\n".join(lines).rstrip() + "\n"


def inspect_url(
    url: str,
    out_dir: Path,
    viewports: List[Tuple[int, int]],
    wait_ms: int = 600,
) -> Dict[str, Any]:
    from playwright.sync_api import sync_playwright

    out_dir.mkdir(parents=True, exist_ok=True)
    vp_reports: List[Dict[str, Any]] = []

    with sync_playwright() as p:
        browser = p.chromium.launch(headless=True)
        try:
            for w, h in viewports:
                label = f"{w}x{h}"
                context = browser.new_context(viewport={"width": w, "height": h}, device_scale_factor=1)
                page = context.new_page()
                sink: Dict[str, List[Dict[str, Any]]] = {"console": [], "pageerrors": [], "http_errors": []}
                attach_runtime_listeners(page, sink)

                page.goto(url, wait_until="domcontentloaded", timeout=20000)
                if wait_ms > 0:
                    time.sleep(wait_ms / 1000.0)

                vp_png = out_dir / f"viewport-{label}.png"
                fp_png = out_dir / f"fullpage-{label}.png"
                page.screenshot(path=str(vp_png), full_page=False)
                page.screenshot(path=str(fp_png), full_page=True)

                dom_audit = page.evaluate(LAYOUT_AUDIT_JS)
                all_issues = merge_runtime_errors_into_issues(dom_audit.get("issues", []), sink)

                vp_reports.append(
                    {
                        "label": label,
                        "width": w,
                        "height": h,
                        "title": dom_audit.get("title", ""),
                        "viewport_screenshot": str(vp_png.resolve()),
                        "fullpage_screenshot": str(fp_png.resolve()),
                        "document_scroll": dom_audit.get("document_scroll", {"width": w, "height": h}),
                        "counts_by_type": count_by_type(all_issues),
                        "issues": all_issues,
                    }
                )
                context.close()
        finally:
            browser.close()

    total_issues = sum(len(v["issues"]) for v in vp_reports)
    report = {
        "url": url,
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "total_issues": total_issues,
        "viewports": vp_reports,
    }

    json_path = out_dir / "audit-report.json"
    md_path = out_dir / "audit-summary.md"
    json_path.write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    md_path.write_text(render_markdown_summary(report), encoding="utf-8")
    return report


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Capture Playwright screenshots and run pixel-level DOM layout geometry audit on a Web UI."
    )
    parser.add_argument("--url", required=True, help="Target HTTP/HTTPS URL to inspect")
    parser.add_argument("--out-dir", required=True, help="Output directory for PNG screenshots and audit reports")
    parser.add_argument(
        "--viewports",
        default="1440x900,1100x760",
        help="Comma-separated list of WxH viewports (default: 1440x900,1100x760)",
    )
    parser.add_argument(
        "--wait-ms",
        type=int,
        default=600,
        help="Extra settle delay in milliseconds after navigation before screenshot & DOM audit (default: 600)",
    )
    args = parser.parse_args()

    try:
        viewports = parse_viewports(args.viewports)
    except ValueError as exc:
        sys.stderr.write(f"Invalid --viewports: {exc}\n")
        return 2

    ensure_playwright_env()
    out_dir = Path(args.out_dir).expanduser().resolve()
    report = inspect_url(url=args.url, out_dir=out_dir, viewports=viewports, wait_ms=args.wait_ms)

    print(f"UI Inspection completed for {args.url} ({report['total_issues']} total finding(s))")
    for vp in report["viewports"]:
        print(f"  [{vp['label']}] {len(vp['issues'])} finding(s)")
        print(f"    - Viewport PNG:  {vp['viewport_screenshot']}")
        print(f"    - Full-page PNG: {vp['fullpage_screenshot']}")
        for iss in vp["issues"][:6]:
            print(f"      * [{iss['type']}] {iss['message']}")
        if len(vp["issues"]) > 6:
            print(f"      * ... (+{len(vp['issues']) - 6} more in audit-summary.md)")
    print(f"  JSON Report:     {out_dir / 'audit-report.json'}")
    print(f"  Markdown Report: {out_dir / 'audit-summary.md'}")
    print(
        "\nIMPORTANT FOR AGENT: Open the generated .png files using your image viewer tool "
        "(view_image / read_file) to inspect visual aesthetics, contrast, spacing, and composition!"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

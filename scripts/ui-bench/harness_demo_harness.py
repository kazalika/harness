#!/usr/bin/env python3
"""
harness_demo_harness.py — Self-contained 0-token visual & DOM-geometry testbench for Harness Web UI.

Safety & Self-Hosting Invariants:
- NEVER touches or kills the user's live `harness ui` / `harness up` daemon on port 7470.
- Creates an isolated temporary HARNESS_HOME via `tempfile.mkdtemp()`, launches the tested
  `--harness-bin` on `--port 0` (ephemeral loopback port), and seeds realistic Chat & Team Run
  state directly on disk for 0 LLM tokens.
- Captures 9 canonical screens across desktop (1440x900) and compact laptop (1180x780) viewports,
  running the pixel-level DOM layout geometry audit from `inspect_ui.py` on every state.
- Cleanly sends SIGTERM only to its own temporary child PID and removes the temporary HARNESS_HOME.
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from inspect_ui import (  # noqa: E402
    LAYOUT_AUDIT_JS,
    attach_runtime_listeners,
    count_by_type,
    ensure_playwright_env,
    merge_runtime_errors_into_issues,
)


DEMO_CHAT_ID = "chat_20261220-091500_demo01"
DEMO_CHAT_SECONDARY_ID = "chat_20261220-084000_demo02"
DEMO_RUN_ID = "run_20261220-092000_demo01"


def write_json(path: Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")


def write_jsonl(path: Path, records: List[Dict[str, Any]]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    lines = [json.dumps(r, ensure_ascii=False) for r in records]
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")


def seed_demo_state(tmp_home: Path) -> None:
    """Populate state/{chats,runs} with rich, deterministic 0-token demo records."""
    state_dir = tmp_home / "state"

    # 1. Primary Demo Single Chat (thoughts, tool calls, Markdown code+table, 3-button permission card)
    project = tmp_home / "nebula-gateway"
    project.mkdir(exist_ok=True)
    (project / "demo.go").write_text("package demo\n" + "".join(f"// Line {i} <b>\n" for i in range(2, 120)), encoding="utf-8")
    chat_dir = state_dir / "chats" / DEMO_CHAT_ID
    write_json(
        chat_dir / "chat.json",
        {
            "id": DEMO_CHAT_ID,
            "title": "SSE backpressure & memory budget table",
            "pinned": True,
            "created_at": "2026-12-20T09:15:00Z",
            "updated_at": "2026-12-20T09:18:42Z",
            "cwd": str(project),
            "backend": "agy",
            "model": "Gemini 4 Carbon",
            "effort": "high",
            "tier": "frontier",
            "persona_id": "reviewer",
            "skills": ["harness-meta"],
            "autonomy": "workspace-auto",
            "turn_count": 2,
            "total_tool_calls": 3,
        },
    )

    assistant_md = (
        "### Разбор буферизации SSE и восстановления по `after_seq`\n\n"
        "Канал подписчика (`subscriberBufferSize = 256`) изолирует медленных клиентов без блокировки записи в `events.jsonl`:\n\n"
        "| Профиль нагрузки | Буфер канала | Память (50 клиентов) | Стратегия догоняющего чтения |\n"
        "| :--- | :---: | :---: | :--- |\n"
        "| Idle / Heartbeat | `64` | `~1.2 MiB` | Live push без пропусков |\n"
        "| Burst Streaming | `256` | `~4.8 MiB` | Non-blocking drop + `after_seq` |\n"
        "| Heavy Benchmark | `512` | `~9.6 MiB` | Coalesced snapshot replay |\n\n"
        "```go\n"
        "select {\n"
        "case subCh <- ev:\n"
        "default:\n"
        "    // Slow consumer reconnects cleanly via ?after_seq=<lastSeen>\n"
        "}\n"
        "```"
    )

    chat_events: List[Dict[str, Any]] = [
        {
            "seq": 1,
            "timestamp": "2026-12-20T09:15:05Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "user_message",
            "payload": {
                "text": "Сведи таблицу памяти для 50 параллельных SSE-клиентов и покажи паттерн non-blocking отправки."
            },
        },
        {
            "seq": 2,
            "timestamp": "2026-12-20T09:15:07Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "thought_delta",
            "payload": {
                "text": "Проверю internal/store/journal.go и internal/server/sse.go: буфер 256 событий и replay через after_seq."
            },
        },
        {
            "seq": 3,
            "timestamp": "2026-12-20T09:15:08Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "tool_call",
            "payload": {
                "tool_call_id": "tc_chat_01",
                "tool_name": "read_file",
                "tool_status": "completed",
                "tool_args": {"path": "internal/store/journal.go", "lines": "15-175"},
            },
        },
        {
            "seq": 4,
            "timestamp": "2026-12-20T09:15:12Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "assistant_message",
            "payload": {
                "text": assistant_md,
                "duration_ms": 4380,
                "tool_calls_count": 1,
                "usage": {
                    "input_tokens": 2840, "cached_read_tokens": 1420,
                    "output_tokens": 520,
                    "thought_tokens": 310,
                    "total_tokens": 3670,
                },
            },
        },
        {
            "seq": 5,
            "timestamp": "2026-12-20T09:18:10Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "user_message",
            "payload": {
                "text": f"[demo.go]({project.as_uri()}/demo.go#L10-L25) Запусти профилирование fan-out бенчмарка и сохрани heap-профиль в /tmp/sse-fanout.pprof."
            },
        },
        {
            "seq": 6,
            "timestamp": "2026-12-20T09:18:12Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "thought_delta",
            "payload": {
                "text": "Запись профиля вне рабочего каталога требует явного разрешения пользователя в режиме workspace-auto."
            },
        },
        {
            "seq": 7,
            "timestamp": "2026-12-20T09:18:13Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "tool_call",
            "payload": {
                "tool_call_id": "tc_chat_02",
                "tool_name": "run_command",
                "tool_status": "running",
                "tool_args": {
                    "command": "go test -bench=BenchmarkSSEFanout -benchmem -memprofile=/tmp/sse-fanout.pprof ./internal/server"
                },
            },
        },
        {
            "seq": 8,
            "timestamp": "2026-12-20T09:18:14Z",
            "scope": "chat",
            "target_id": DEMO_CHAT_ID,
            "type": "permission_requested",
            "payload": {
                "request_id": "perm_demo_chat_01",
                "tool_name": "run_command",
                "title": "Write heap profile outside workspace Cwd (/tmp/sse-fanout.pprof)",
                "args": {
                    "command": "go test -bench=BenchmarkSSEFanout -benchmem -memprofile=/tmp/sse-fanout.pprof ./internal/server"
                },
            },
        },
    ]
    chat_events.append({
        "seq": 9, "timestamp": "2026-12-20T09:18:15Z", "scope": "chat", "target_id": DEMO_CHAT_ID,
        "type": "chat_spawned_run", "payload": {"run_id": DEMO_RUN_ID, "team_id": "starter-pair"},
    })
    write_jsonl(chat_dir / "events.jsonl", chat_events)

    # Secondary sidebar chat for realistic navigation list density
    chat2_dir = state_dir / "chats" / DEMO_CHAT_SECONDARY_ID
    write_json(
        chat2_dir / "chat.json",
        {
            "id": DEMO_CHAT_SECONDARY_ID,
            "title": "Design UI Studio persona topology",
            "pinned": False,
            "created_at": "2026-12-20T08:40:00Z",
            "updated_at": "2026-12-20T08:52:00Z",
            "cwd": str(project),
            "backend": "codex",
            "model": "gpt-6.3-astra",
            "effort": "medium",
            "tier": "coder",
            "turn_count": 4,
            "total_tool_calls": 6,
        },
    )
    write_jsonl(chat2_dir / "events.jsonl", [])

    # 2. Rich Demo Team Run (`starter-pair` with 5 roles in thinking/tool/hibernated/waiting_approval,
    #    2 board artifacts, team_send, user question card, and Final Run Report #1)
    run_dir = state_dir / "runs" / DEMO_RUN_ID
    artifacts_dir = run_dir / "artifacts"
    (run_dir / "agents").mkdir(parents=True, exist_ok=True)
    (run_dir / "worktrees").mkdir(parents=True, exist_ok=True)
    artifacts_dir.mkdir(parents=True, exist_ok=True)

    arch_content = (
        "# Architecture: CAS Artifact Board & Loopback Guard\n\n"
        "## 1. Optimistic Concurrency Control\n"
        "- Every write validates `expected_revision` under per-board mutex before atomic temp-file rename.\n"
        "- Prevents silent lost updates when `@coder` and `@architect` refine specs concurrently.\n\n"
        "## 2. Cross-Port Cookie Defense (`127.0.0.1`)\n"
        "| Boundary Check | Header / Mechanism | Policy |\n"
        "| :--- | :--- | :--- |\n"
        "| Session Cookie | `HttpOnly; SameSite=Strict` | Blocks third-party site requests |\n"
        "| Port Isolation | `Sec-Fetch-Site: same-origin` | Rejects `same-site` requests from other localhost ports |\n"
        "| Script Execution | `script-src 'self'` | Strict CSP + `escapeHTML` prior to Markdown tags |\n"
    )
    review_content = (
        "# Architecture & Security Review Notes\n\n"
        "- **[APPROVED]** Atomic rename + `_index.json` revision tracking preserves crash consistency.\n"
        "- **[MINOR]** Verify compact laptop viewport (`1180x780`) so 3-column cockpit keeps feed readable.\n"
    )

    (artifacts_dir / "architecture.md").write_text(arch_content, encoding="utf-8")
    (artifacts_dir / "review-notes.md").write_text(review_content, encoding="utf-8")
    write_json(
        artifacts_dir / "_index.json",
        {
            "artifacts": {
                "architecture.md": {
                    "name": "architecture.md",
                    "summary": "CAS optimistic locking & Sec-Fetch-Site same-origin boundary",
                    "revision": 2,
                    "author": "architect",
                    "size_bytes": len(arch_content.encode("utf-8")),
                    "updated_at": "2026-12-20T09:26:10Z",
                },
                "review-notes.md": {
                    "name": "review-notes.md",
                    "summary": "Architecture & security review checklist (0 blockers, 1 minor)",
                    "revision": 1,
                    "author": "reviewer_arch",
                    "size_bytes": len(review_content.encode("utf-8")),
                    "updated_at": "2026-12-20T09:27:05Z",
                },
            }
        },
    )

    now_iso = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    write_json(
        run_dir / "run.json",
        {
            "id": DEMO_RUN_ID,
            "team_id": "starter-pair",
            "team_name": "Инженерная поставка фичи",
            "entry_agent_id": "lead",
            "goal": "Реализовать доску артефактов с CAS-ревизиями, строгим CSP и проверкой адаптивности Team Room. Проверить сохранение истории, доставку сообщений между участниками, управление правами и отображение состояний каждого агента. Подготовить отчёт с результатами тестирования на широких и компактных экранах и приложить снимки интерфейса.",
            "source_chat_id": DEMO_CHAT_ID,
            "profile_set": "hybrid-agy-codex",
            "cwd": str(project),
            "unattended": False,
            "autonomy": "mixed",
            "stop_condition": "on_complete",
            "max_wall_time": "60m",
            "max_total_turns": 32,
            "status": "running",
            "recommended_artifacts": ["architecture.md", "review-notes.md"],
            "created_at": "2026-12-20T09:20:00Z",
            "started_at": "2026-12-20T09:20:01Z",
            "updated_at": now_iso,
            "agents": {
                "lead": {
                    "agent_id": "lead",
                    "persona_id": "curator",
                    "backend": "agy",
                    "model": "Gemini 4 Neon",
                    "effort": "high",
                    "autonomy": "workspace-auto",
                    "status": "thinking",
                    "turns_completed": 3,
                    "turns_in_current_scope": 3,
                    "tool_calls": 6,
                    "can_complete": True,
                    "updated_at": now_iso,
                },
                "architect": {
                    "agent_id": "architect",
                    "persona_id": "reviewer",
                    "backend": "agy",
                    "model": "Gemini 4 Carbon",
                    "effort": "high",
                    "autonomy": "workspace-auto",
                    "status": "hibernated",
                    "turns_completed": 2,
                    "turns_in_current_scope": 2,
                    "tool_calls": 5,
                    "can_complete": False,
                    "updated_at": now_iso,
                },
                "coder": {
                    "agent_id": "coder",
                    "persona_id": "coder",
                    "backend": "codex",
                    "model": "gpt-6.3-astra",
                    "effort": "medium",
                    "autonomy": "full-auto",
                    "status": "tool",
                    "current_tool": "go_test",
                    "turns_completed": 2,
                    "turns_in_current_scope": 2,
                    "tool_calls": 9,
                    "can_complete": False,
                    "updated_at": now_iso,
                },
                "reviewer_arch": {
                    "agent_id": "reviewer_arch",
                    "persona_id": "reviewer",
                    "backend": "agy",
                    "model": "Gemini 4 Carbon",
                    "effort": "high",
                    "autonomy": "supervised",
                    "status": "waiting_approval",
                    "turns_completed": 1,
                    "turns_in_current_scope": 1,
                    "tool_calls": 2,
                    "can_complete": False,
                    "updated_at": now_iso,
                },
                "reviewer_sec": {
                    "agent_id": "reviewer_sec",
                    "persona_id": "reviewer",
                    "backend": "agy",
                    "model": "Gemini 4 Carbon",
                    "effort": "high",
                    "autonomy": "workspace-auto",
                    "status": "hibernated",
                    "turns_completed": 1,
                    "turns_in_current_scope": 1,
                    "tool_calls": 2,
                    "can_complete": False,
                    "updated_at": now_iso,
                },
            },
            "metrics": {
                "total_turns": 9,
                "total_tool_calls": 24,
                "input_tokens": 28400,
                "output_tokens": 6150,
                "thought_tokens": 3900,
                "total_tokens": 38450,
                "wall_time_ms": 194000,
            },
        },
    )

    # Note: Two `run_completed` milestones across iterative rounds ensure the Web UI renders
    # `Final Run Report #1` (and `#2`) alongside continuation dividers, `team_send`, permission
    # approval cards, and an active `agent_asked_user` prompt card!
    run_events: List[Dict[str, Any]] = [
        {
            "seq": 1,
            "timestamp": "2026-12-20T09:22:10Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "artifact_updated",
            "agent_id": "architect",
            "payload": {
                "name": "architecture.md",
                "revision": 2,
                "author": "architect",
                "summary": "CAS optimistic locking & Sec-Fetch-Site same-origin boundary",
            },
        },
        {
            "seq": 2,
            "timestamp": "2026-12-20T09:24:00Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "run_completed",
            "agent_id": "lead",
            "payload": {
                "status": "completed",
                "completion_status": "completed",
                "summary": "Базовый контракт `ArtifactBoard` с CAS-ревизиями и `Sec-Fetch-Site` фильтром реализован и покрыт unit-тестами (`go test ./...` — PASS).",
                "recommended_artifacts": ["architecture.md", "review-notes.md"],
            },
        },
        {
            "seq": 3,
            "timestamp": "2026-12-20T09:26:00Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "run_continued",
            "agent_id": "lead",
            "payload": {"target_agent_id": "lead"},
        },
        {
            "seq": 4,
            "timestamp": "2026-12-20T09:27:05Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "run_completed",
            "agent_id": "lead",
            "payload": {
                "status": "completed",
                "completion_status": "completed",
                "summary": "Ревью архитектуры и CSP завершено: `0` блокеров, отчёт зафиксирован в `review-notes.md`.",
                "recommended_artifacts": ["review-notes.md"],
            },
        },
        {
            "seq": 5,
            "timestamp": "2026-12-20T09:28:00Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "run_continued",
            "agent_id": "lead",
            "payload": {"target_agent_id": "lead"},
        },
        {
            "seq": 6,
            "timestamp": "2026-12-20T09:28:12Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "message_queued",
            "agent_id": "lead",
            "payload": {
                "from": "lead",
                "to": "coder",
                "priority": "high",
                "summary": "Проверь поведение трёхколоночного **Team Room** на ноутбучном экране `1180x780` и прогони регрессионные тесты.",
                "artifact_refs": ["architecture.md", "review-notes.md"],
            },
        },
        {
            "seq": 7,
            "timestamp": "2026-12-20T09:28:25Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "permission_requested",
            "agent_id": "reviewer_arch",
            "payload": {
                "request_id": "perm_demo_run_01",
                "tool_name": "inspect_ui",
                "title": "Run headless Chromium geometry audit on 1440x900 & 1180x780",
            },
        },
        {
            "seq": 8,
            "timestamp": "2026-12-20T09:28:40Z",
            "scope": "run",
            "target_id": DEMO_RUN_ID,
            "type": "agent_asked_user",
            "agent_id": "lead",
            "payload": {
                "question": "Оставляем правую панель **Artifacts Board** раскрытой по умолчанию на экранах `1180px`, или делаем компактный переключатель вкладок?",
                "unattended": False,
            },
        },
    ]
    for sender, recipient in [("lead", "architect"), ("architect", "coder")]:
        run_events.append({
            "seq": len(run_events) + 1, "timestamp": now_iso, "scope": "run",
            "target_id": DEMO_RUN_ID, "type": "message_queued", "agent_id": sender,
            "payload": {"message_id": recipient, "from": sender, "to": recipient, "summary": f"Сверьте реализацию с архитектурой доски. {project.as_uri()}/demo.go#L10-L25"},
        })
    for kind, agent, payload in [
        ("turn_completed", "architect", {"usage": {"input_tokens": 200, "cached_read_tokens": 180,
                                                   "thought_tokens": 10, "output_tokens": 40, "total_tokens": 250}}),
        ("message_delivered", "coder", {"message_ids": ["coder"]}),
    ]:
        run_events.append({"seq": len(run_events)+1, "timestamp": now_iso, "scope":"run",
                           "target_id":DEMO_RUN_ID, "type":kind, "agent_id":agent, "payload":payload})
    write_jsonl(run_dir / "events.jsonl", run_events)


def start_temp_daemon(harness_bin: Path, tmp_home: Path) -> Tuple[subprocess.Popen[str], int, str, List[str]]:
    """Launch isolated `harness --home <tmp_home> up --port 0` and wait until ready."""
    init_res = subprocess.run(
        [str(harness_bin), "--home", str(tmp_home), "init"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        timeout=15,
    )
    if init_res.returncode != 0:
        raise RuntimeError(f"harness init failed ({init_res.returncode}):\n{init_res.stdout}")

    logs: List[str] = []
    proc = subprocess.Popen(
        [str(harness_bin), "--home", str(tmp_home), "up", "--port", "0", "--open=false"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )

    def drain_stdout() -> None:
        assert proc.stdout is not None
        for line in proc.stdout:
            logs.append(line.rstrip("\n"))

    t = threading.Thread(target=drain_stdout, daemon=True)
    t.start()

    port_file = tmp_home / "state" / "daemon.port"
    token_file = tmp_home / "state" / "auth.token"

    deadline = time.monotonic() + 15.0
    bound_port: Optional[int] = None
    auth_token: Optional[str] = None

    while time.monotonic() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(
                f"Temporary harness daemon exited prematurely with code {proc.returncode}:\n" + "\n".join(logs)
            )
        if port_file.is_file() and token_file.is_file():
            raw_port = port_file.read_text(encoding="utf-8").strip()
            raw_tok = token_file.read_text(encoding="utf-8").strip()
            if raw_port.isdigit() and int(raw_port) > 0 and len(raw_tok) >= 32:
                bound_port = int(raw_port)
                auth_token = raw_tok
                try:
                    with urllib.request.urlopen(f"http://127.0.0.1:{bound_port}/", timeout=1.5) as resp:
                        if resp.status == 200:
                            break
                except (urllib.error.URLError, OSError):
                    pass
        time.sleep(0.1)

    if not bound_port or not auth_token:
        proc.terminate()
        raise RuntimeError("Timed out waiting for temporary harness daemon to bind port:\n" + "\n".join(logs))

    return proc, bound_port, auth_token, logs


def stop_temp_daemon(proc: Optional[subprocess.Popen[str]]) -> None:
    """Cleanly terminate ONLY our own child process (never pkill/killall)."""
    if proc is None or proc.poll() is not None:
        return
    try:
        proc.terminate()
        proc.wait(timeout=5.0)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=3.0)


def capture_state(
    page: Any,
    sink: Dict[str, List[Dict[str, Any]]],
    out_dir: Path,
    filename: str,
    label: str,
    wait_ms: int,
) -> Dict[str, Any]:
    if wait_ms > 0:
        time.sleep(wait_ms / 1000.0)

    png_path = out_dir / filename
    page.screenshot(path=str(png_path), full_page=False)
    dom_audit = page.evaluate(LAYOUT_AUDIT_JS)
    issues = merge_runtime_errors_into_issues(dom_audit.get("issues", []), sink)

    # Clear per-screen runtime error sink so findings are attributed to the exact screen that caused them
    sink["console"].clear()
    sink["pageerrors"].clear()
    sink["http_errors"].clear()

    return {
        "id": filename.replace(".png", ""),
        "label": label,
        "screenshot": str(png_path.resolve()),
        "viewport": dom_audit.get("viewport", {}),
        "document_scroll": dom_audit.get("document_scroll", {}),
        "counts_by_type": count_by_type(issues),
        "issues": issues,
    }


def render_harness_audit_md(report: Dict[str, Any]) -> str:
    lines: List[str] = [
        "# Harness Web UI — Comprehensive Visual & DOM Geometry Audit",
        "",
        f"- **Binary Tested:** `{report['harness_bin']}`",
        f"- **Ephemeral Loopback Port Used:** `127.0.0.1:{report['ephemeral_port']}` (isolated temporary `HARNESS_HOME`, `0` LLM tokens)",
        f"- **Generated At (UTC):** `{report['generated_at']}`",
        f"- **Screens Audited:** `{len(report['screens'])}`",
        f"- **Total Automated Findings:** **{report['total_issues']}**",
        "",
        "> **CRITICAL INSTRUCTION FOR UI CRITIC & FRONTEND CRAFTSMAN:** "
        "Open **all 9 PNG screenshots** below with your image viewer tool (`view_image` / `read_file`)! "
        "Inspect visual hierarchy, button alignment, contrast, Markdown table/code rendering, and 3-column density at `1180x780`.",
        "",
        "## Summary Table",
        "",
        "| # | Screen | Viewport | Findings | Screenshot |",
        "| :---: | :--- | :---: | :---: | :--- |",
    ]

    for idx, sc in enumerate(report["screens"], start=1):
        vp = f"{sc['viewport'].get('width', '?')}x{sc['viewport'].get('height', '?')}"
        lines.append(f"| {idx} | {sc['label']} | `{vp}` | **{len(sc['issues'])}** | `{sc['screenshot']}` |")

    lines.append("")

    for sc in report["screens"]:
        vp = f"{sc['viewport'].get('width', '?')}x{sc['viewport'].get('height', '?')}"
        lines.append(f"## `{sc['id']}.png` — {sc['label']} (`{vp}`)")
        lines.append("")
        lines.append(f"- **Screenshot:** `{sc['screenshot']}`")
        lines.append("")
        if not sc["issues"]:
            lines.append("✓ Zero automated DOM geometry, console, or network defects detected on this screen.")
            lines.append("")
            continue
        for idx, iss in enumerate(sc["issues"], start=1):
            lines.append(f"{idx}. **[{iss['type']}]** (`{iss['severity']}`) `{iss['selector']}` — {iss['message']}")
        lines.append("")

    return "\n".join(lines).rstrip() + "\n"


def run_demo_audit(harness_bin: Path, out_dir: Path, wait_ms: int = 500, keep_temp: bool = False) -> Dict[str, Any]:
    from playwright.sync_api import sync_playwright

    if not harness_bin.is_file() or not os.access(harness_bin, os.X_OK):
        raise FileNotFoundError(
            f"Harness binary not found or not executable: {harness_bin} (run `make build` first)"
        )

    out_dir.mkdir(parents=True, exist_ok=True)
    tmp_home = Path(tempfile.mkdtemp(prefix="harness-ui-demo-"))
    proc: Optional[subprocess.Popen[str]] = None

    try:
        proc, port, token, _ = start_temp_daemon(harness_bin, tmp_home)
        seed_demo_state(tmp_home)
        base_url = f"http://127.0.0.1:{port}"

        screens: List[Dict[str, Any]] = []

        with sync_playwright() as p:
            browser = p.chromium.launch(headless=True)
            try:
                context = browser.new_context(viewport={"width": 1440, "height": 900}, device_scale_factor=1)
                page = context.new_page()
                page.add_init_script("""window.EventSource = class extends EventSource {
                    constructor(url) {
                        super(url);
                        if (url.includes('/chats/')) window.chatSource = this;
                    }
                }""")
                sink: Dict[str, List[Dict[str, Any]]] = {"console": [], "pageerrors": [], "http_errors": []}
                attach_runtime_listeners(page, sink)

                # 1. Login Guard (unauthenticated root)
                page.goto(f"{base_url}/", wait_until="domcontentloaded", timeout=15000)
                page.wait_for_selector("form[action='/auth/bootstrap']", timeout=10000)
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "01-login-guard.png",
                        "Loopback Authentication Guard (Unauthenticated)",
                        wait_ms,
                    )
                )

                # Authenticate via /auth/bootstrap?token=...
                page.goto(f"{base_url}/auth/bootstrap?token={token}", wait_until="domcontentloaded", timeout=15000)
                page.wait_for_selector("#app-shell", timeout=10000)
                page.wait_for_selector("#sidebar-list .nav-item", timeout=10000)

                # 2. New Single Chat Form
                page.click("[data-action='new-chat']")
                page.wait_for_selector("#form-create-chat", timeout=10000)
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "02-chat-new-form.png",
                        "New Single Chat Creation Form",
                        wait_ms,
                    )
                )

                # 3. Active Single Chat Stream (thoughts, tools, Markdown table+code, 3-button permission card)
                page.click(f".entry[data-action='select-chat'][data-id='{DEMO_CHAT_ID}']")
                page.wait_for_selector("#chat-stream .perm-card", timeout=10000)
                # Ensure Turn 1's thinking block is also open or keep Turn 1 Markdown + Turn 2 open thinking & perm card visible
                page.evaluate(
                    """() => {
                      const stream = document.getElementById('chat-stream');
                      if (stream) stream.scrollTop = Math.max(0, stream.scrollHeight - stream.clientHeight);
                    }"""
                )
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "03-chat-active-stream.png",
                        "Active Single Chat (Thoughts, Tool Calls, Permission Card & Markdown)",
                        wait_ms,
                    )
                )

                page.click('[data-action=metrics]')
                assert '50%' in page.inner_text('.chat-total')
                page.click('[data-action=metrics]')
                page.fill('#chat-input', 'draft <tag>')
                assert page.locator('.draft-mark:visible').count() == 1
                assert page.evaluate("""async () => {
                    const feed = document.querySelector('#chat-stream');
                    const first = feed.firstElementChild;
                    const actions = () => feed.querySelector('[data-turn]:last-of-type .actions') ||
                        [...feed.querySelectorAll('.actions')].at(-1);
                    const send = (seq,type,text) => chatSource.dispatchEvent(new MessageEvent('message',
                        {data:JSON.stringify({seq,type,payload:{text}})}));
                    const wait = () => new Promise(resolve=>setTimeout(resolve,120));
                    actions().open = true;
                    await wait();
                    send(10,'thought_delta',' continued');
                    await wait();
                    if (!actions().open) return false;
                    actions().open = false;
                    feed.scrollTop = 0;
                    feed.dispatchEvent(new WheelEvent('wheel',{deltaY:-40}));
                    await wait();
                    const top = feed.scrollTop;
                    send(11,'thought_delta',' final');
                    send(12,'text_delta','answer '.repeat(400));
                    await wait();
                    return !actions().open && actions().textContent.includes('continued final') &&
                        first === feed.firstElementChild && feed.scrollTop === top &&
                        !!document.querySelector('[data-action=follow]').offsetWidth;
                }""")
                page.click('[data-action=follow]')

                def resize(key: str) -> None:
                    handle = page.locator(f'[data-resize="{key}"]')
                    handle.evaluate("el => Promise.all(el.parentElement.getAnimations().map(a => a.finished))")
                    assert handle.evaluate("""el => {
                        const style = getComputedStyle(el);
                        return style.position !== 'static' && style.cursor === 'col-resize' &&
                               style.touchAction === 'none' &&
                               parseFloat(getComputedStyle(el, '::before').width) >= 1;
                    }"""), key
                    bounds = handle.bounding_box()
                    x, y = bounds["x"] + 4, bounds["y"] + 50
                    page.mouse.move(x, y)
                    page.mouse.down()
                    page.mouse.move(x - 44, y, steps=5)
                    assert page.locator("html.resizing").count() == 1
                    page.mouse.up()
                    assert not page.locator("html.resizing").count()
                    page.wait_for_function("key => Number(localStorage.getItem('harness.w.'+key)) > 0", arg=key)
                    assert abs(handle.bounding_box()["x"] - bounds["x"]) > 24
                    handle.dblclick()
                    assert abs(handle.bounding_box()["x"] - bounds["x"]) < 2

                page.wait_for_selector(".mini-sheet svg")
                assert page.evaluate("""async () => {
                    const {renderMarkdown} = await import('/static/markdown.js');
                    const root = document.createElement('div');
                    root.innerHTML = renderMarkdown(
                        '`file:///tmp/demo.go#L2-L3` [Описание <b> & код](file:///tmp/second.go#L5) ' +
                        '`cat file:///tmp/demo.go`'
                    );
                    const chips = root.querySelectorAll('.file-chip');
                    return chips.length === 2 && chips[0].dataset.path === '/tmp/demo.go' &&
                           chips[0].dataset.start === '2' && chips[0].dataset.end === '3' &&
                           chips[1].textContent === '§ Описание <b> & код' && !root.querySelector('b') &&
                           root.querySelector('code').textContent === 'cat file:///tmp/demo.go';
                }""")
                page.click(".file-chip")
                page.wait_for_selector("#peek .highlight")
                assert page.locator("#peek .highlight").count() == 16
                assert not page.locator("#peek pre b").count()
                assert "demo.go:10–25" in page.locator("#peek .peek-head").inner_text()
                assert "119 строк" in page.locator("#peek .peek-meta").inner_text()
                assert page.locator("#peek pre").evaluate("""pre => {
                    const number = pre.querySelector('i');
                    const style = getComputedStyle(number);
                    return style.fontStyle === 'normal' && style.userSelect === 'none' &&
                           number.offsetWidth >= 24 && parseFloat(style.marginRight) > 0 &&
                           pre.textContent.startsWith('package demo');
                }""")
                resize("peek")
                page.click("[data-action=close-peek]")
                page.click(".quotas")
                refresh = page.get_by_role("button", name="Обновить квоты")
                assert refresh.inner_text().strip() == "↻" and refresh.get_attribute("title")
                assert refresh.evaluate("""b => {
                    const r = b.getBoundingClientRect(), s = b.firstElementChild.getBoundingClientRect();
                    return b.offsetWidth === b.offsetHeight && b.offsetWidth >= 26 &&
                        Math.abs(r.x+r.width/2-s.x-s.width/2)<0.5 && Math.abs(r.y+r.height/2-s.y-s.height/2)<0.5;
                }""")
                url = "**/api/system/status?quotas=1&refresh=1"
                quotas = {
                    "agy": {"groups": [{"name": "Gemini", "buckets": [{"window": "5h", "remaining_pct": 100}]}]},
                    "codex": {"groups": [{"description": "Plan: prolite", "buckets": [{"window": "weekly", "remaining_pct": 79}]}]},
                }
                page.route(url, lambda route: route.fulfill(json={"quotas": quotas}), times=1)
                refresh.click()
                page.wait_for_selector("text=✓ Обновлено")
                assert page.locator("#pop .bucket").count() == 2
                assert page.locator("#pop .quota-idle").all_inner_texts() == ["не начато", "Нет данных", "—"]
                codex = page.locator("#pop section").filter(has_text="prolite")
                assert "79%" in codex.inner_text() and "5ч" not in codex.inner_text()
                page.route(url, lambda route: route.fulfill(json={"quotas": {}, "quota_errors": {"codex": "timeout"}}), times=1)
                refresh.click()
                page.wait_for_selector("#quota-status.warn")
                assert "codex" in page.inner_text("#quota-status") and "79%" in codex.inner_text()
                daily = {"groups": [{"buckets": [{"window": "24h", "remaining_pct": 23}]}]}
                page.route(url, lambda route: route.fulfill(json={"quotas": {"codex": daily}}), times=1)
                refresh.click()
                page.wait_for_selector("text=✓ Обновлено")
                assert "23%" in page.inner_text(".quotas") and "24h" in page.inner_text("#pop")
                page.keyboard.press("Escape")
                assert not page.locator("select").count()

                # Exercise both role builders without launching a paid session.
                def pick(field, value: str) -> None:
                    field.locator("..").locator(".pick").click()
                    page.locator(f"#picker-menu [data-value='{value}']").click()
                    assert field.input_value() == value

                def check_roles(form_selector: str) -> None:
                    form = page.locator(form_selector)
                    pick(form.locator("[name=team_id]"), "starter-pair")
                    assert form.locator("[data-role]").count() == 2
                    coder = form.locator("[data-role=coder]")
                    pick(coder.locator("[data-field=backend]"), "codex")
                    assert coder.locator("[data-field=model]").input_value()
                    form.locator("[data-action=grant-all]").click()
                    assert form.locator("[data-field=autonomy]").evaluate_all(
                        "els => els.every(el => el.value === 'full-auto')"
                    )

                page.click("[data-action=open-promote-modal]")
                check_roles("#form-promote-chat")
                page.click("[data-action=close-modal]")

                # 4. Launch Team Run Form
                page.wait_for_selector("#sidebar-header [data-action='new-run']", timeout=10000)
                page.click("[data-action='new-run']")
                page.wait_for_selector("#form-create-run", timeout=10000)
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "04-team-new-form.png",
                        "Launch Team Run Creation Form",
                        wait_ms,
                    )
                )

                check_roles("#form-create-run")

                # 5. Team Room Spatial Canvas (1440x900)
                page.click(f".entry[data-action='select-run'][data-id='{DEMO_RUN_ID}']")
                page.wait_for_selector(".run-cockpit .agent-card", timeout=10000)
                page.wait_for_selector(".run-cockpit .feed-event-complete", timeout=10000)
                # Position feed so Final Run Report #1, team_send, permission card, and ask_user card are visible
                page.evaluate(
                    """() => {
                      const feed = document.getElementById('run-feed-stream');
                      if (feed) feed.scrollTop = feed.scrollHeight;
                    }"""
                )
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "05-team-room-cockpit.png",
                        "Team Room Spatial Canvas (1440x900 Desktop)",
                        wait_ms,
                    )
                )

                resize("side")
                page.locator("#run-feed-stream .file-chip").last.click()
                page.wait_for_selector("#peek .highlight")
                assert page.locator("#peek .highlight").count() == 16
                page.click("[data-action=close-peek]")
                assert not page.locator(".plane .pulse, .plane animateMotion").count()
                assert page.locator(".plane .wire.live").count() == 1
                assert page.locator(".plane .wire.queued").count() == 1
                assert "В очереди (1)" in page.text_content(".plane")
                assert "go_test" in page.text_content(".plane")
                page.click('[data-action=room-metrics]')
                assert "180 (90%)" in page.inner_text('.role-metrics')
                # Mixed old/new ACP, cached writes, interrupted streams and Codex.
                assert page.evaluate("""async () => {
                    const {roleMetrics, chatUsage} = await import('/static/views/metrics.js');
                    const old = {input_tokens:10,cached_read_tokens:85,cached_write_tokens:5,output_tokens:5,total_tokens:105};
                    const current = {...old,input_tokens:100};
                    const codex = {input_tokens:100,cached_read_tokens:30,output_tokens:5,total_tokens:105};
                    const event = (type,usage,agent_id='gem') => ({type,agent_id,payload:{usage}});
                    const events = [event('turn_completed',codex,'cdx'),event('turn_completed',old),
                        event('turn_started'),event('usage_update',old),event('usage_update',current),
                        event('tool_call'),event('turn_cancelled_or_failed',current),event('turn_started'),
                        event('tool_call'),event('usage_update',current),event('run_completed')];
                    const mixed = {input_tokens:210,cached_read_tokens:255,cached_write_tokens:15,
                                   output_tokens:15,total_tokens:315,turns_completed:1};
                    const run = {agents:{cdx:codex,gem:mixed},metrics:{total_tokens:420,total_turns:2}};
                    const root = document.createElement('div');
                    const cells = row => [...root.querySelector(row).cells].slice(2,6).map(c=>c.textContent).join('|');
                    const open = [event('turn_started'),event('tool_call'),event('usage_update',old)];
                    for (const end of [[],[event('turn_cancelled_or_failed')],[event('run_failed')],
                                       [event('run_stopped')],[event('run_paused'),event('turn_started')],
                                       [event('run_completed'),event('turn_cancelled_or_failed',current)]]) {
                        root.innerHTML = roleMetrics({agents:{gem:{}}},open.concat(end));
                        if (cells('tfoot tr') !== '0|1|10|90 (90%)') return false;
                    }
                    root.innerHTML = roleMetrics(run,events);
                    return cells('tbody tr:last-child') === '2|2|30|270 (90%)' &&
                           cells('tfoot tr') === '3|2|100|300 (75%)' &&
                           chatUsage([event('assistant_message',old),event('usage_update',current),
                             event('turn_failed',current)]).includes('Новые вх. 20 · Кэш 180 (90%)');
                }""")
                page.click('[data-action=room-metrics]')
                for mode in ("workspace-auto", "supervised", "full-auto"):
                    assert page.locator(f".agent-card [data-access='{mode}']").count() > 0
                page.click("[data-action=goal]")
                page.wait_for_selector(".task-brief[aria-expanded=true]")
                page.click("[data-action=goal]")
                page.locator(".artifact-chip").first.click()
                page.wait_for_selector(".artifact-viewer-body")
                resize("art")
                page.click(".artifacts-hdr [data-action=close-artifacts]")
                page.click(".agent-card[data-agent=coder]")
                assert page.input_value("#run-msg-target") == "coder"
                assert page.locator(".team-history > :first-child").evaluate(
                    "el => el.getBoundingClientRect().bottom <= innerHeight"
                )
                stamp = page.locator(".room-sheet .seal").text_content()
                assert "ЛИСТ R-01" in stamp and "REV 2" in stamp
                page.click("[data-action=configure]")
                page.wait_for_selector("#configure .role")
                assert page.input_value("#configure [data-field=persona_id]") == "coder"
                assert page.input_value("#configure [data-field=autonomy]") == "full-auto"
                page.click("button[data-mode=artifacts]")
                page.wait_for_selector(".artifact-viewer-body")
                screens.append(capture_state(page, sink, out_dir, "06-inspector-drawer.png",
                                             "Agent inspector and artifacts", wait_ms))
                assert page.evaluate("""() => {
                    const bounds = selector => document.querySelector(selector).getBoundingClientRect();
                    return bounds('.artifacts-pane').top >= bounds('.run-header').bottom &&
                           bounds('.artifacts-pane').right <= bounds('.feed-pane').left;
                }""")
                page.click(".artifacts-hdr [data-action=close-artifacts]")
                page.click("[data-action=filter-agent][data-agent=all]")
                page.click("button[data-mode=stream]")
                page.wait_for_selector(".stream .feed-pane")
                page.click("button[data-mode=graph]")
                page.click("[data-action=theme]")
                page.click("[data-action=room-metrics]")
                screens.append(capture_state(page, sink, out_dir, "07-dark-graph.png",
                                             "Full Graph · Dark", wait_ms))
                page.click("[data-action=theme]")
                page.click("[data-action=room-metrics]")
                page.click("button[data-mode=split]")

                # 8. Library Screen (SVG Topology Graph & YAML Source Editor)
                page.fill('#run-msg-input','run draft')
                page.fill('.ask-reply-input','reply draft')
                page.click(".top-tab[data-nav='library']")
                page.wait_for_selector(".library-split .topology-svg-wrap svg", timeout=10000)
                if page.locator(".nav-item[data-action='select-entity'][data-id='starter-pair']").count() > 0:
                    page.click(".nav-item[data-action='select-entity'][data-id='starter-pair']")
                page.click("[data-action='validate-entity']")
                page.wait_for_selector(".validation-box", timeout=10000)
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "08-library-teams-graph.png",
                        "Library Inspector (SVG Team Topology Graph & Validator Editor)",
                        wait_ms,
                    )
                )

                # 9. Team Room Compact Laptop Viewport (1180x780)
                page.click(".top-tab[data-nav='chats']")
                assert page.input_value('#chat-input') == 'draft <tag>'
                page.set_viewport_size({"width": 1180, "height": 780})
                page.click(".top-tab[data-nav='runs']")
                page.click(".entry[data-action='select-run']")
                page.wait_for_selector(".run-cockpit .agent-card", timeout=10000)
                page.wait_for_selector(".run-cockpit .feed-event", timeout=10000)
                assert page.input_value('#run-msg-input') == 'run draft'
                assert page.input_value('.ask-reply-input') == 'reply draft'
                screens.append(
                    capture_state(
                        page,
                        sink,
                        out_dir,
                        "09-team-room-compact-1180.png",
                        "Team Room Spatial Canvas (1180x780 Compact Laptop)",
                        wait_ms,
                    )
                )

                context.close()
            finally:
                browser.close()

        total_issues = sum(len(s["issues"]) for s in screens)
        report = {
            "harness_bin": str(harness_bin),
            "ephemeral_port": port,
            "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "total_issues": total_issues,
            "screens": screens,
        }

        write_json(out_dir / "harness-ui-audit.json", report)
        (out_dir / "harness-ui-audit.md").write_text(render_harness_audit_md(report), encoding="utf-8")
        return report
    finally:
        stop_temp_daemon(proc)
        if not keep_temp:
            shutil.rmtree(tmp_home, ignore_errors=True)


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Run isolated 0-token visual & DOM geometry audit of Harness Web UI across 9 screens."
    )
    parser.add_argument(
        "--harness-bin",
        default="./bin/harness",
        help="Path to compiled harness binary to test (default: ./bin/harness)",
    )
    parser.add_argument(
        "--out-dir",
        default="/tmp/harness-ui-audit",
        help="Directory to write the 9 PNG screenshots and harness-ui-audit.{json,md} (default: /tmp/harness-ui-audit)",
    )
    parser.add_argument(
        "--wait-ms",
        type=int,
        default=450,
        help="Settle time in milliseconds before each screen capture (default: 450)",
    )
    parser.add_argument(
        "--keep-temp",
        action="store_true",
        help="Keep temporary HARNESS_HOME directory after exit for debugging",
    )
    args = parser.parse_args()

    ensure_playwright_env()
    harness_bin = Path(args.harness_bin).expanduser().resolve()
    out_dir = Path(args.out_dir).expanduser().resolve()

    report = run_demo_audit(
        harness_bin=harness_bin,
        out_dir=out_dir,
        wait_ms=args.wait_ms,
        keep_temp=args.keep_temp,
    )

    print(
        f"Harness Web UI Demo Audit finished on ephemeral port 127.0.0.1:{report['ephemeral_port']} "
        f"({len(report['screens'])} screens, {report['total_issues']} total finding(s)):"
    )
    for sc in report["screens"]:
        vp = f"{sc['viewport'].get('width', '?')}x{sc['viewport'].get('height', '?')}"
        print(f"  - [{vp}] {sc['screenshot']} ({len(sc['issues'])} finding(s))")
    print(f"  - Summary MD:   {out_dir / 'harness-ui-audit.md'}")
    print(f"  - Detailed JSON:{out_dir / 'harness-ui-audit.json'}")
    print(
        "\nIMPORTANT FOR AGENT: Open every generated .png screenshot with your image viewer tool "
        "(view_image / read_file) to inspect visual polish, alignment, contrast, and composition!"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

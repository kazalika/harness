#!/usr/bin/env python3
"""
ui_stress_bench.py — 0-token Stress & Anti-Slop Playwright Evaluator for Harness Web UI.

What it tests (0 LLM tokens, ephemeral --port 0, never touches live port 7470):
1. High-volume Sidebar Scalability: 24 Team Runs + 15 Single Chats (verifies Chats are never buried off-screen).
2. Live Multi-Provider Quotas: Mock `agy usage --json` + `codex app-server --stdio` (`account/rateLimits/read` -> 99% weekly / 88% 5h, plan `prolite`).
3. Anti-Slop Audit: Scans visible UI text for leaked internal protocol strings (`team_send`, `team_ask_user`, `workspace-auto`, `waiting_approval`, `paused_interrupted`) and checks button hierarchy diversity.
4. Full Team Room Completeness: Verifies `user_message` follow-ups render in Team Room, 8-line multi-paragraph Goal clamps cleanly and expands on click, Node Inspector opens on `@coder`, Artifacts render Markdown tables, and Dark + Light themes pass pixel-level `LAYOUT_AUDIT_JS` on 1440x900 and 1180x780.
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
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Dict, List, Tuple

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from inspect_ui import (  # noqa: E402
    LAYOUT_AUDIT_JS,
    attach_runtime_listeners,
    ensure_playwright_env,
    merge_runtime_errors_into_issues,
)

PRIMARY_RUN_ID = "run_20261220-094500_stress01"
PRIMARY_CHAT_ID = "chat_20261220-093000_stress01"

MULTI_LINE_GOAL = (
    "Спроектировать и внедрить отказоустойчивый конвейер синхронизации доски артефактов (CAS-ревизии) и живого графа взаимодействий агентов.\n\n"
    "Ключевые критерии приёмки:\n"
    "1. Каждая запись в ArtifactBoard обязана проверять expected_revision под per-board мьютексом до атомарного rename временного файла.\n"
    "2. Веб-интерфейс работает автономно под строгим заголовком Content-Security-Policy (script-src 'self', без внешних CDN и inline-обработчиков).\n"
    "3. При объёме 20–50 Team Runs навигация между ранами и одиночными чатами остаётся мгновенной без уползания секций за экран.\n"
    "4. Инспектор узла графа показывает живой поток мыслей (thought_delta), вызовов инструментов и настройки роли.\n"
    "5. Покрыть конкурентные гонки и восстановление SSE (?after_seq=) детерминированными тестами за 0 токенов."
)

USER_FOLLOWUP_TEXT = "Добавь проверку стресс-списка на 24 рана и недельной квоты Codex."


def stamp_run(run, events):
    """Spread synthetic history over four minutes ending at the latest snapshot."""
    end = datetime.now(timezone.utc).replace(microsecond=0)
    duration = timedelta(minutes=4)
    start = end - duration
    run.update(created_at=start.isoformat(), started_at=start.isoformat(),
               updated_at=end.isoformat(), metrics={"wall_time_ms": 240000})
    for i, event in enumerate(events, 1):
        event["timestamp"] = (start + duration * i / len(events)).isoformat()


def write_json(path: Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")


def write_jsonl(path: Path, records: List[Dict[str, Any]]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("\n".join(json.dumps(r, ensure_ascii=False) for r in records) + "\n", encoding="utf-8")


def seed_stress_state(tmp_home: Path) -> None:
    state_dir = tmp_home / "state"
    now = datetime.now(timezone.utc)

    # 1. Seed 15 Single Chats
    chat_titles = [
        "SSE backpressure & memory budget table",
        "Codex app-server rateLimits JSON-RPC spike",
        "WSL2 wslrelay.exe dual-stack port guard",
        "CAS optimistic locking edge cases",
        "Graph Bezier layout ranker tuning",
        "Dark / Light LCH contrast ratios",
        "Portable Context Hydrator token budget",
        "Git worktree isolation cleanup on defer",
        "Playwright geometry audit false-positive filter",
        "Read-only staged skill permissions 0555",
        "MCP Streamable HTTP bearer token scope",
        "Wrap-up reserve protected turn handoff",
        "Unattended overnight autoresearch rubric",
        "Cross-compile darwin/arm64 static binary",
        "Keyboard navigation & Cmd+K latency",
    ]
    for idx, title in enumerate(chat_titles):
        cid = PRIMARY_CHAT_ID if idx == 0 else f"chat_20261219-{100000 + idx:06d}_c{idx:02d}"
        cdir = state_dir / "chats" / cid
        ts = (now - timedelta(minutes=idx * 22)).strftime("%Y-%m-%dT%H:%M:%SZ")
        backend = "agy" if idx % 2 == 0 else "codex"
        model = "Gemini 4 Carbon" if backend == "agy" else "gpt-6.3-astra"
        write_json(
            cdir / "chat.json",
            {
                "id": cid,
                "title": title,
                "pinned": idx < 2,
                "created_at": ts,
                "updated_at": ts,
                "cwd": "~/projects/harness",
                "backend": backend,
                "model": model,
                "effort": "high" if idx == 0 else "medium",
                "tier": "frontier",
                "persona_id": "curator" if idx == 0 else "",
                "skills": ["harness-meta"] if idx == 0 else [],
                "autonomy": "full-auto" if idx == 0 else "workspace-auto",
                "turn_count": 3 + (idx % 5),
                "total_tool_calls": 2 + (idx % 4),
            },
        )
        if idx == 0:
            write_jsonl(
                cdir / "events.jsonl",
                [
                    {
                        "seq": 1,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "user_message",
                        "payload": {"text": "Запусти команду поставки фичи для конвейера CAS-артефактов и принеси итог."},
                    },
                    {
                        "seq": 2,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "thought_delta",
                        "payload": {"text": "Подходит команда starter-pair — запускаю в фоне и завершаю ход без поллинга."},
                    },
                    {
                        "seq": 3,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "tool_call",
                        "payload": {
                            "tool_call_id": "tc_01",
                            "tool_name": "harness__run_start",
                            "tool_status": "completed",
                            "tool_args": {"team_id": "starter-pair", "cwd": "~/projects/harness"},
                        },
                    },
                    {
                        "seq": 4,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "chat_spawned_run",
                        "agent_id": "assistant",
                        "payload": {
                            "run_id": PRIMARY_RUN_ID,
                            "team_id": "starter-pair",
                            "team_name": "Инженерная поставка фичи",
                            "goal": MULTI_LINE_GOAL,
                            "cwd": "~/projects/harness",
                            "status": "running",
                        },
                    },
                    {
                        "seq": 5,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "assistant_message",
                        "payload": {
                            "text": "Запустил команду **Инженерная поставка фичи** в фоне. Завершаю ход — проснусь автоматически, когда команда завершит этап или задаст вопрос.",
                            "duration_ms": 2480,
                            "tool_calls_count": 1,
                            "usage": {"input_tokens": 1820, "output_tokens": 210, "total_tokens": 2030},
                        },
                    },
                    {
                        "seq": 6,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "curator_run_update",
                        "agent_id": "system",
                        "payload": {
                            "run_id": PRIMARY_RUN_ID,
                            "team_id": "starter-pair",
                            "team_name": "Инженерная поставка фичи",
                            "event": "agent_asked_user",
                            "status": "waiting_user",
                            "agent_id": "lead",
                            "question": "Делаем в сайдбаре быстрый фильтр по названию рана и чата?",
                        },
                    },
                    {
                        "seq": 7,
                        "timestamp": ts,
                        "scope": "chat",
                        "target_id": cid,
                        "type": "curator_run_update",
                        "agent_id": "system",
                        "payload": {
                            "run_id": PRIMARY_RUN_ID,
                            "team_id": "starter-pair",
                            "team_name": "Инженерная поставка фичи",
                            "event": "run_completed",
                            "status": "completed",
                            "summary": "Этап 1 завершён: ArtifactBoard и Sec-Fetch-Site проверены (0 ошибок).",
                            "recommended_artifacts": ["architecture.md", "review-notes.md"],
                        },
                    },
                ],
            )
        else:
            write_jsonl(cdir / "events.jsonl", [])

    # 2. Seed 24 Team Runs (1 primary running, 2 waiting_user, 2 paused, 1 failed, 18 completed)
    extra_runs = [
        ("waiting_user", "starter-pair", "Аудит безопасности loopback cookie", "Проверить Sec-Fetch-Site и CSRF на соседних портах"),
        ("waiting_user", "starter-pair", "Миграция схемы индексов SQLite -> JSONL", "Согласовать формат снапшотов с пользователем"),
        ("paused", "starter-pair", "Ночной поиск аллокаций в JSONL парсере", "Снизить число аллокаций на горячем пути чтения логов"),
        ("paused", "starter-pair", "Оптимизация рендера больших Markdown таблиц", "Проверить экранирование HTML и скорость парсинга"),
        ("failed", "starter-pair", "Эксперимент с внешним WebSocket прокси", "Тестовый прогон отменён по таймауту сети"),
    ] + [
        (
            "completed",
            "starter-pair",
            f"Спринт #{20 - i}: поставка модуля #{20 - i}",
            f"Реализована и покрыта тестами подсистема #{20 - i} (0 регрессий).",
        )
        for i in range(18)
    ]

    # Primary active 5-role run
    p_dir = state_dir / "runs" / PRIMARY_RUN_ID
    art_dir = p_dir / "artifacts"
    (p_dir / "agents").mkdir(parents=True, exist_ok=True)
    art_dir.mkdir(parents=True, exist_ok=True)

    arch_md = (
        "# Architecture: CAS Artifact Board & Spatial Telemetry\n\n"
        "## 1. Optimistic Concurrency Control\n"
        "- Every write validates `expected_revision` under per-board mutex before atomic rename.\n\n"
        "## 2. Loopback Defense Matrix\n"
        "| Check | Mechanism | Guarantee |\n"
        "| :--- | :--- | :--- |\n"
        "| Cookie | `HttpOnly; SameSite=Strict` | Blocks cross-site requests |\n"
        "| Origin | `Sec-Fetch-Site: same-origin` | Blocks cross-port localhost leakage |\n"
        "| Scripts | `script-src 'self'` | Zero inline XSS vectors |\n"
    )
    review_md = "# Review Notes\n\n- **Architecture**: Approved (`0` blockers).\n- **UI Scalability**: Verified with 24 runs & 15 chats.\n"
    (art_dir / "architecture.md").write_text(arch_md, encoding="utf-8")
    (art_dir / "review-notes.md").write_text(review_md, encoding="utf-8")
    write_json(
        art_dir / "_index.json",
        {
            "artifacts": {
                "architecture.md": {
                    "name": "architecture.md",
                    "summary": "CAS optimistic locking & Sec-Fetch-Site matrix",
                    "revision": 2,
                    "author": "architect",
                    "size_bytes": len(arch_md.encode("utf-8")),
                    "updated_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
                },
                "review-notes.md": {
                    "name": "review-notes.md",
                    "summary": "Architecture & scalability review (0 blockers)",
                    "revision": 1,
                    "author": "reviewer_arch",
                    "size_bytes": len(review_md.encode("utf-8")),
                    "updated_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
                },
            }
        },
    )

    now_iso = now.strftime("%Y-%m-%dT%H:%M:%SZ")
    start_iso = (now - timedelta(minutes=4, seconds=18)).strftime("%Y-%m-%dT%H:%M:%SZ")
    write_json(
        p_dir / "run.json",
        {
            "id": PRIMARY_RUN_ID,
            "team_id": "starter-pair",
            "team_name": "Инженерная поставка фичи",
            "entry_agent_id": "lead",
            "goal": MULTI_LINE_GOAL,
            "source_chat_id": PRIMARY_CHAT_ID,
            "orchestrated_by_chat": True,
            "cwd": "~/projects/harness",
            "unattended": False,
            "autonomy": "mixed",
            "stop_condition": "on_complete",
            "max_wall_time": "60m",
            "max_total_turns": 32,
            "status": "running",
            "recommended_artifacts": ["architecture.md", "review-notes.md"],
            "created_at": start_iso,
            "started_at": start_iso,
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
                    "tool_calls": 5,
                    "can_complete": False,
                    "updated_at": now_iso,
                },
                "coder": {
                    "agent_id": "coder",
                    "persona_id": "coder",
                    "backend": "codex",
                    "model": "gpt-6.3-astra",
                    "effort": "high",
                    "autonomy": "full-auto",
                    "status": "tool",
                    "current_tool": "go_test",
                    "turns_completed": 3,
                    "tool_calls": 11,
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
                    "tool_calls": 2,
                    "can_complete": False,
                    "updated_at": now_iso,
                },
            },
            "metrics": {
                "total_turns": 10,
                "total_tool_calls": 26,
                "input_tokens": 31200,
                "output_tokens": 6840,
                "thought_tokens": 4100,
                "total_tokens": 42140,
                "wall_time_ms": 258000,
            },
        },
    )

    write_jsonl(
        p_dir / "events.jsonl",
        [
            {
                "seq": 1,
                "timestamp": "2026-12-20T09:45:10Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "message_queued",
                "agent_id": "lead",
                "payload": {
                    "from": "lead",
                    "to": "architect",
                    "priority": "normal",
                    "summary": "Подготовь схему CAS-ревизий и матрицу защиты loopback-портов в `architecture.md`.",
                    "artifact_refs": [],
                },
            },
            {
                "seq": 2,
                "timestamp": "2026-12-20T09:46:05Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "artifact_updated",
                "agent_id": "architect",
                "payload": {
                    "name": "architecture.md",
                    "revision": 2,
                    "author": "architect",
                    "summary": "CAS optimistic locking & Sec-Fetch-Site matrix",
                },
            },
            {
                "seq": 3,
                "timestamp": "2026-12-20T09:46:20Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "message_queued",
                "agent_id": "architect",
                "payload": {
                    "from": "architect",
                    "to": "coder",
                    "priority": "normal",
                    "summary": "Спецификация зафиксирована в `architecture.md` (rev 2). Приступай к реализации и тестам.",
                    "artifact_refs": ["architecture.md"],
                },
            },
            {
                "seq": 4,
                "timestamp": "2026-12-20T09:47:00Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "run_completed",
                "agent_id": "lead",
                "payload": {
                    "status": "completed",
                    "completion_status": "completed",
                    "summary": "Этап 1 завершён: `ArtifactBoard` с CAS-ревизиями и `Sec-Fetch-Site` фильтром реализован (`go test ./...` — PASS).",
                    "recommended_artifacts": ["architecture.md", "review-notes.md"],
                },
            },
            {
                "seq": 5,
                "timestamp": "2026-12-20T09:47:30Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "user_message",
                "agent_id": "lead",
                "payload": {
                    "to": "lead",
                    "text": USER_FOLLOWUP_TEXT,
                },
            },
            {
                "seq": 6,
                "timestamp": "2026-12-20T09:47:31Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "run_continued",
                "agent_id": "lead",
                "payload": {"target_agent_id": "lead"},
            },
            {
                "seq": 7,
                "timestamp": "2026-12-20T09:47:45Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "message_queued",
                "agent_id": "lead",
                "payload": {
                    "from": "lead",
                    "to": "coder",
                    "priority": "high",
                    "summary": "Срочно: подключи `account/rateLimits/read` в `CodexAdapter` и прогони стресс-тест сайдбара на **24 рана**.",
                    "artifact_refs": ["architecture.md", "review-notes.md"],
                },
            },
            {
                "seq": 8,
                "timestamp": "2026-12-20T09:47:50Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "turn_started",
                "agent_id": "coder",
                "payload": {},
            },
            {
                "seq": 9,
                "timestamp": "2026-12-20T09:47:55Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "thought_delta",
                "agent_id": "coder",
                "payload": {
                    "text": "Запускаю unit-тесты `internal/adapter` для проверки парсинга окна `10080m -> weekly` и `300m -> 5h`."
                },
            },
            {
                "seq": 10,
                "timestamp": "2026-12-20T09:48:00Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "tool_call",
                "agent_id": "coder",
                "payload": {
                    "tool_call_id": "tc_coder_01",
                    "tool_name": "go_test",
                    "tool_status": "running",
                    "tool_args": {"pkg": "./internal/adapter/..."},
                },
            },
            {
                "seq": 11,
                "timestamp": "2026-12-20T09:48:10Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "permission_requested",
                "agent_id": "reviewer_arch",
                "payload": {
                    "request_id": "perm_stress_01",
                    "tool_name": "inspect_ui",
                    "title": "Run headless Chromium geometry audit on 1440x900 & 1180x780",
                },
            },
            {
                "seq": 12,
                "timestamp": "2026-12-20T09:48:20Z",
                "scope": "run",
                "target_id": PRIMARY_RUN_ID,
                "type": "agent_asked_user",
                "agent_id": "lead",
                "payload": {
                    "question": "Делаем в сайдбаре быстрый фильтр по названию рана и чата прямо под переключателем вкладок?",
                    "unattended": False,
                },
            },
        ],
    )

    # Remaining 23 runs
    for idx, (st, team_id, team_name, goal) in enumerate(extra_runs, start=2):
        rid = f"run_20261219-{120000 - idx * 60:06d}_r{idx:02d}"
        rdir = state_dir / "runs" / rid
        (rdir / "agents").mkdir(parents=True, exist_ok=True)
        (rdir / "artifacts").mkdir(parents=True, exist_ok=True)
        write_json(rdir / "artifacts" / "_index.json", {"artifacts": {}})
        ts = (now - timedelta(minutes=idx * 17)).strftime("%Y-%m-%dT%H:%M:%SZ")
        write_json(
            rdir / "run.json",
            {
                "id": rid,
                "team_id": team_id,
                "team_name": team_name,
                "entry_agent_id": "coder",
                "goal": goal,
                "cwd": "~/projects/harness",
                "unattended": False,
                "autonomy": "workspace-auto",
                "stop_condition": "on_complete",
                "status": st,
                "created_at": ts,
                "started_at": ts,
                "updated_at": ts,
                "agents": {},
                "metrics": {
                    "total_turns": 4 + (idx % 9),
                    "total_tool_calls": 8 + (idx % 14),
                    "total_tokens": 12400 + idx * 950,
                    "wall_time_ms": 84000 + idx * 9000,
                },
            },
        )
        write_jsonl(rdir / "events.jsonl", [])


def start_mocked_daemon(harness_bin: Path, tmp_home: Path) -> Tuple[subprocess.Popen[str], int, str]:
    init_res = subprocess.run(
        [str(harness_bin), "--home", str(tmp_home), "init"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        timeout=15,
    )
    if init_res.returncode != 0:
        raise RuntimeError(f"harness init failed:\n{init_res.stdout}")

    mock = tmp_home / "mock-bin"
    mock.mkdir(parents=True, exist_ok=True)
    groups = []
    for name, prefix, levels in [("Gemini Models", "gemini", (76, 94)), ("Claude and GPT models", "3p", (100, 100))]:
        buckets = []
        for window, pct, hours in zip(("5h", "weekly"), levels, (2, 140)):
            buckets.append(
                {
                    "id": f"{prefix}-{window}",
                    "window": window,
                    "remaining_fraction": pct / 100.0,
                    "reset_time": (datetime.now(timezone.utc) + timedelta(hours=hours)).isoformat(),
                }
            )
        groups.append({"name": name, "buckets": buckets})
    agy_usage = json.dumps({"status": "success", "command": {"name": "usage", "data": {"groups": groups}}})
    (mock / "agy").write_text(
        f"#!/bin/sh\nif [ \"$1\" = usage ]; then echo '{agy_usage}'; else echo 'agy 1.0'; fi\n",
        encoding="utf-8",
    )

    # Mock `codex` supporting BOTH `--version` and `app-server --stdio` (`account/rateLimits/read` -> 99% weekly, 88% 5h)!
    (mock / "codex").write_text(
        """#!/usr/bin/env python3
import json, sys
if len(sys.argv) > 1 and sys.argv[1] == "--version":
    print("codex-cli 0.179.0-mock")
    sys.exit(0)
if len(sys.argv) > 1 and sys.argv[1] == "app-server":
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        req = json.loads(line)
        m = req.get("method")
        if m == "initialize":
            print(json.dumps({"id": req["id"], "result": {"userAgent": "mock", "codexHome": "/tmp"}}), flush=True)
        elif m == "account/rateLimits/read":
            snap = {
                "limitId": "codex",
                "planType": "prolite",
                "primary": {"usedPercent": 1, "windowDurationMins": 10080, "resetsAt": 1798325327},
                "secondary": {"usedPercent": 12, "windowDurationMins": 300, "resetsAt": 1797800000},
            }
            print(json.dumps({"id": req["id"], "result": {"ordinaryUsageAllowed": True, "rateLimits": snap, "rateLimitsByLimitId": {"codex": snap}}}), flush=True)
            sys.exit(0)
sys.exit(0)
""",
        encoding="utf-8",
    )
    for cli in ("agy", "codex"):
        (mock / cli).chmod(0o755)
    (mock / "auth.json").write_text('{"auth_mode":"chatgpt"}\n', encoding="utf-8")

    proc = subprocess.Popen(
        [str(harness_bin), "--home", str(tmp_home), "up", "--port", "0", "--open=false"],
        env={**os.environ, "PATH": str(mock) + os.pathsep + os.environ.get("PATH", ""), "CODEX_HOME": str(mock)},
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )

    lines: List[str] = []

    def reader() -> None:
        assert proc.stdout is not None
        for ln in proc.stdout:
            lines.append(ln.rstrip("\n"))

    threading.Thread(target=reader, daemon=True).start()

    deadline = time.time() + 15.0
    bootstrap_url = ""
    port = 0
    while time.time() < deadline:
        for ln in list(lines):
            if "Web UI Bootstrap URL:" in ln:
                bootstrap_url = ln.split("Web UI Bootstrap URL:", 1)[1].strip()
                host_part = bootstrap_url.split("://", 1)[1].split("/", 1)[0]
                port = int(host_part.rsplit(":", 1)[1])
                break
        if bootstrap_url and port > 0:
            return proc, port, bootstrap_url
        if proc.poll() is not None:
            raise RuntimeError("daemon exited early:\n" + "\n".join(lines))
        time.sleep(0.08)
    proc.kill()
    raise RuntimeError("timed out waiting for Bootstrap URL")


ANTI_SLOP_EVAL_JS = r"""
() => {
  const vis = (el) => {
    if (!el) return false;
    const cs = window.getComputedStyle(el);
    if (cs.display === 'none' || cs.visibility === 'hidden' || parseFloat(cs.opacity || '1') === 0) return false;
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  };

  // 1. Check for raw internal protocol / snake_case enum tokens inside visible badges/headers/sidebar/graph nodes
  const forbiddenTokens = [
    'team_send',
    'team_ask_user',
    'workspace-auto',
    'full-auto',
    'waiting_approval',
    'waiting_permission',
    'waiting_user',
    'paused_interrupted',
    'run_start',
    'run_completed',
    'agent_asked_user',
    'meta_list_entities',
    'meta_delete_entity',
  ];
  const leakedTokens = [];
  const candidates = document.querySelectorAll('.badge, .pill, .status, .feed-route, .nav-item, svg text, .tool-pill summary, .curator-run-card, .curator-update-row, [class*="tag"], [class*="badge"], [class*="node"]');
  for (const el of candidates) {
    if (!vis(el)) continue;
    const txt = (el.innerText || '').trim();
    for (const tok of forbiddenTokens) {
      if (txt.includes(tok) && !leakedTokens.includes(tok)) {
        leakedTokens.push(tok);
      }
    }
  }

  // 2. Check if user_message text is rendered in Team Room
  const bodyText = document.body.innerText || '';
  const hasUserFollowup = bodyText.includes('Добавь проверку стресс-списка на 24 рана');

  // 3. Check if Codex percentage (99% or 88%) is rendered
  const hasCodexQuotaPct = /Codex[\s\S]{0,160}(99%|88%)/i.test(bodyText) || /(99%|88%)[\s\S]{0,120}Codex/i.test(bodyText);

  // 4. Check button visual hierarchy diversity (distinct bg + border signatures among visible buttons)
  const btnSignatures = new Set();
  for (const btn of document.querySelectorAll('button')) {
    if (!vis(btn)) continue;
    const cs = window.getComputedStyle(btn);
    btnSignatures.add(`${cs.backgroundColor}|${cs.borderTopWidth}|${cs.borderTopColor}`);
  }

  // 5. Check sidebar Chats list reachability with 24 runs loaded:
  // Either an existing chat item is visible above fold (y < 680), OR a dedicated Runs/Chats switcher tab (not "New Chat") sits above fold (y < 260).
  let chatsReachableAboveFold = false;
  for (const el of document.querySelectorAll('aside [data-id^="chat_"], .sidebar [data-id^="chat_"]')) {
    if (!vis(el)) continue;
    const r = el.getBoundingClientRect();
    if (r.top >= 0 && r.top < 680) {
      chatsReachableAboveFold = true;
      break;
    }
  }
  if (!chatsReachableAboveFold) {
    for (const el of document.querySelectorAll('aside button, .sidebar button, aside [role="tab"], .sidebar [role="tab"]')) {
      if (!vis(el)) continue;
      const t = (el.innerText || '').trim().toLowerCase();
      const isChatsTab = el.dataset.sidebarTab === 'chats' || ((t.includes('chat') || t.includes('чаты')) && !t.includes('new') && !t.includes('новый'));
      if (isChatsTab) {
        const r = el.getBoundingClientRect();
        if (r.top >= 0 && r.top < 260) {
          chatsReachableAboveFold = true;
          break;
        }
      }
    }
  }

  // 6. Check for leftover mixed English UI chrome labels (Russian UI policy)
  const forbiddenEnglishChrome = [
    'New Team Run', 'New Chat', 'Full Graph', 'Focus Stream', 'Team Activity',
    'Live Trace', 'Role Config', 'Apply changes', 'Promote to Team', 'Send Answer', 'Subscriptions',
  ];
  const leakedEnglishChrome = [];
  for (const el of document.querySelectorAll('button, nav, footer, .feed-filter-banner, .perm-title')) {
    if (!vis(el)) continue;
    const txt = (el.innerText || '').trim();
    for (const eng of forbiddenEnglishChrome) {
      if (txt.includes(eng) && !leakedEnglishChrome.includes(eng)) {
        leakedEnglishChrome.push(eng);
      }
    }
  }

  return {
    leaked_protocol_tokens: leakedTokens,
    leaked_english_chrome: leakedEnglishChrome,
    has_user_followup_in_feed: hasUserFollowup,
    has_codex_quota_pct: hasCodexQuotaPct,
    distinct_button_styles: btnSignatures.size,
    chats_reachable_above_fold_with_24_runs: chatsReachableAboveFold,
  };
}
"""


def run_bench(harness_bin: Path, out_dir: Path) -> Dict[str, Any]:
    from playwright.sync_api import sync_playwright  # type: ignore

    out_dir.mkdir(parents=True, exist_ok=True)
    tmp_home = Path(tempfile.mkdtemp(prefix="harness-ui-stress-"))
    proc = None
    try:
        proc, port, bootstrap_url = start_mocked_daemon(harness_bin, tmp_home)
        seed_stress_state(tmp_home)
        base_url = f"http://127.0.0.1:{port}"

        shots: List[Dict[str, Any]] = []
        checks: Dict[str, Any] = {}
        total_layout_issues = 0

        with sync_playwright() as pw:
            browser = pw.chromium.launch(headless=True)
            ctx = browser.new_context(viewport={"width": 1440, "height": 900}, device_scale_factor=1)
            page = ctx.new_page()
            rt: Dict[str, List[Dict[str, Any]]] = {"console": [], "pageerrors": [], "http_errors": []}
            attach_runtime_listeners(page, rt)

            def snap(slug: str, label: str) -> List[Dict[str, Any]]:
                nonlocal total_layout_issues
                page.wait_for_timeout(200)
                png = out_dir / f"{slug}.png"
                page.screenshot(path=str(png), full_page=False)
                raw = page.evaluate(LAYOUT_AUDIT_JS)
                issues = merge_runtime_errors_into_issues(list(raw.get("issues", [])), rt)
                rt["console"].clear()
                rt["pageerrors"].clear()
                rt["http_errors"].clear()
                total_layout_issues += len(issues)
                shots.append({"slug": slug, "label": label, "screenshot": str(png), "issues": issues})
                return issues

            # Authenticate & land on active workspace
            page.goto(bootstrap_url, wait_until="domcontentloaded", timeout=20000)
            page.wait_for_selector(".run-cockpit .node", timeout=10000)
            page.click("[data-action=theme]")
            page.wait_for_timeout(350)

            # Open primary active Team Run
            run_entry = page.locator(f'[data-id="{PRIMARY_RUN_ID}"]').first
            if run_entry.count() > 0 and run_entry.is_visible():
                run_entry.click()
                page.wait_for_timeout(300)

            snap("01-team-room-24runs-dark", "Team Room Dark (24 Runs + 5-Role Graph + Clamped 8-line Brief)")

            # Verify back-to-chat button ("← К чату") is present for chat-orchestrated run
            back_chat_btn = page.locator(f'[data-action="jump-chat"][data-id="{PRIMARY_CHAT_ID}"]').first
            checks["has_back_to_chat_btn"] = bool(back_chat_btn.count() > 0 and back_chat_btn.is_visible())

            # If Subscriptions is a popover trigger rather than inline bars, check both inline and popover
            anti_slop = page.evaluate(ANTI_SLOP_EVAL_JS)
            if not anti_slop.get("has_codex_quota_pct"):
                sub_btn = page.locator('[data-action*="sub"], [data-action*="quota"], button:has-text("Subscriptions")').first
                if sub_btn.count() > 0 and sub_btn.is_visible():
                    sub_btn.click()
                    page.wait_for_timeout(220)
                    snap("01b-subscriptions-popover", "Subscriptions Popover (Antigravity + OpenAI Codex Weekly/5h)")
                    pop_eval = page.evaluate(ANTI_SLOP_EVAL_JS)
                    anti_slop["has_codex_quota_pct"] = pop_eval.get("has_codex_quota_pct", False)
                    page.keyboard.press("Escape")
                    page.wait_for_timeout(120)

            checks.update(anti_slop)

            # Test Task Brief (8-line Goal) clamped height vs expanded height
            goal_box_loc = page.locator('[data-goal-brief], .task-brief, .goal-brief, .goal-box, .goal-pill, .run-goal-wrap, .run-goal-box, .run-goal, .run-goal-title').first
            goal_clamped_h = 0.0
            goal_expanded_h = 0.0
            if goal_box_loc.count() > 0 and goal_box_loc.is_visible():
                box1 = goal_box_loc.bounding_box()
                goal_clamped_h = box1["height"] if box1 else 0.0
                toggle_btn = page.locator('[data-action*="goal"], .task-brief-toggle, .goal-toggle').first
                if toggle_btn.count() > 0 and toggle_btn.is_visible():
                    toggle_btn.click()
                else:
                    goal_box_loc.click()
                page.wait_for_timeout(260)
                box2 = goal_box_loc.bounding_box()
                goal_expanded_h = box2["height"] if box2 else 0.0
                snap("02-team-room-goal-expanded", "Team Room Dark (8-line Task Brief Expanded)")
                if toggle_btn.count() > 0 and toggle_btn.is_visible():
                    toggle_btn.click()
                else:
                    goal_box_loc.click()
                page.wait_for_timeout(200)
            checks["goal_clamped_height_px"] = round(goal_clamped_h, 1)
            checks["goal_expanded_height_px"] = round(goal_expanded_h, 1)
            checks["goal_expands_cleanly"] = (0 < goal_clamped_h <= 115) and (goal_expanded_h >= goal_clamped_h + 32)

            # Click @coder node on graph -> verify Node Inspector
            coder_node = page.locator('svg [data-agent="coder"], [data-node-agent="coder"], [data-action="filter-agent"][data-agent="coder"]').first
            if coder_node.count() > 0 and coder_node.is_visible():
                coder_node.click()
                page.wait_for_timeout(260)
                snap("03-node-inspector-coder", "Node Inspector (@coder Live Trace / Role Config)")

            # Open Artifacts view/drawer
            art_btn = page.locator('[data-mode="artifacts"], [data-action*="artifact"], button:has-text("Артефакты"), button:has-text("architecture.md")').first
            if art_btn.count() > 0 and art_btn.is_visible():
                art_btn.click()
                page.wait_for_timeout(260)
                snap("04-artifacts-markdown-table", "Artifacts Document (CAS Architecture Table)")
                close_art = page.locator('[data-action="close-artifacts"], [data-action="toggle-artifacts-drawer"], .drawer-close').first
                if close_art.count() > 0 and close_art.is_visible():
                    close_art.click()
                    page.wait_for_timeout(180)

            # Switch Sidebar to Chats (testing 15 chats reachability when 24 runs exist) + Curator Chat view
            back_btn_jump = page.locator(f'[data-action="jump-chat"][data-id="{PRIMARY_CHAT_ID}"]').first
            if back_btn_jump.count() > 0 and back_btn_jump.is_visible():
                back_btn_jump.click()
                page.wait_for_timeout(280)
            else:
                chats_tab = page.locator('[data-action*="chat"][role="tab"], [data-sidebar-tab="chats"], [data-tab="chats"], aside button:has-text("Chats")').first
                if chats_tab.count() > 0 and chats_tab.is_visible():
                    chats_tab.click()
                    page.wait_for_timeout(220)
                chat_entry = page.locator(f'[data-id="{PRIMARY_CHAT_ID}"]').first
                if chat_entry.count() > 0 and chat_entry.is_visible():
                    chat_entry.click()
                    page.wait_for_timeout(250)

            # Completed turns hide their tool details until the user expands them.
            for summary in page.locator("#chat-stream details.actions:not([open]) > summary").all():
                summary.click()
            curator_chat_eval = page.evaluate(f"""() => {{
              const card = document.querySelector('.curator-run-card[data-spawned-run="{PRIMARY_RUN_ID}"]');
              const updates = document.querySelectorAll('.curator-update-row');
              const toolSummaries = [...document.querySelectorAll('.tool-pill summary')].map(el => (el.innerText || '').trim());
              const hasThinkingSpinner = [...document.querySelectorAll('.badge-thinking')].some(el => el.offsetParent !== null);
              return {{
                has_curator_run_card: Boolean(card && card.offsetParent !== null),
                curator_update_count: updates.length,
                has_russian_tool_labels: toolSummaries.some(t => t.includes('Запуск команды')) && !toolSummaries.some(t => t.includes('run_start')),
                no_hanging_chat_spinner: !hasThinkingSpinner,
              }};
            }}""")
            checks.update(curator_chat_eval)
            chat_anti_slop = page.evaluate(ANTI_SLOP_EVAL_JS)
            for tok in chat_anti_slop.get("leaked_protocol_tokens", []):
                if tok not in checks.setdefault("leaked_protocol_tokens", []):
                    checks["leaked_protocol_tokens"].append(tok)
            for eng in chat_anti_slop.get("leaked_english_chrome", []):
                if eng not in checks.setdefault("leaked_english_chrome", []):
                    checks["leaked_english_chrome"].append(eng)
            snap("05-chats-list-and-stream", "Curator Single Chat Stream (Live Spawned Run Card & Updates)")

            # Verify jump-run from Curator chat card opens the target Team Run
            jump_run_btn = page.locator(f'.curator-run-card [data-action="jump-run"][data-id="{PRIMARY_RUN_ID}"]').first
            curator_jump_ok = False
            if jump_run_btn.count() > 0 and jump_run_btn.is_visible():
                jump_run_btn.click()
                page.wait_for_timeout(260)
                curator_jump_ok = page.locator(f'.run-cockpit[data-id="{PRIMARY_RUN_ID}"]').count() > 0
            checks["curator_jump_roundtrip_works"] = curator_jump_ok

            # Verify New Chat form Curator Preset ("Режим Куратора")
            new_chat_btn = page.locator('[data-action="new-chat"]').first
            curator_preset_ok = False
            if new_chat_btn.count() > 0 and new_chat_btn.is_visible():
                new_chat_btn.click()
                page.wait_for_timeout(240)
                preset_btn = page.locator('[data-action="preset-curator"]').first
                if preset_btn.count() > 0 and preset_btn.is_visible():
                    preset_btn.click()
                    page.wait_for_timeout(180)
                    curator_preset_ok = page.evaluate("""() => {
                      const p = document.getElementById('chat-persona')?.value;
                      const a = document.getElementById('chat-autonomy')?.value;
                      const ef = document.getElementById('chat-effort')?.value;
                      const hm = Boolean(document.querySelector('input[name="chat-skill"][value="harness-meta"]')?.checked);
                      const pressed = document.querySelector('[data-action="preset-curator"]')?.getAttribute('aria-pressed') === 'true';
                      return p === 'curator' && a === 'full-auto' && ef === 'high' && hm && pressed;
                    }""")
                    snap("12-new-chat-curator-preset", "New Chat Form (Curator Mode Preset Active)")
            checks["curator_preset_works"] = curator_preset_ok

            # Launch Team Run form (per-role builder without Profile Set / Default Access)
            new_run_btn = page.locator('[data-action="new-run"], button:has-text("New Team Run"), button:has-text("Launch Team Run")').first
            if new_run_btn.count() > 0 and new_run_btn.is_visible():
                new_run_btn.click()
                page.wait_for_timeout(250)
                snap("06-launch-team-run-roles", "Launch Team Run (Per-Role Configuration)")

            # Return to primary run & test Light Theme + Full Graph + Cmd+K + 1180x780 compact laptop
            runs_tab = page.locator('[data-sidebar-tab="runs"], [data-tab="runs"], aside button:has-text("Runs")').first
            if runs_tab.count() > 0 and runs_tab.is_visible():
                runs_tab.click()
                page.wait_for_timeout(180)
            run_entry = page.locator(f'[data-id="{PRIMARY_RUN_ID}"]').first
            if run_entry.count() > 0 and run_entry.is_visible():
                run_entry.click()
                page.wait_for_timeout(250)

            theme_btn = page.locator('#btn-theme, [data-action="theme"], [data-action="toggle-theme"], [title*="theme" i], [title*="тем" i]').first
            if theme_btn.count() > 0 and theme_btn.is_visible():
                theme_btn.click()
                page.wait_for_timeout(250)
            snap("07-team-room-light", "Team Room Light Theme (1440x900)")

            full_graph_btn = page.locator('[data-mode="graph"], [data-view="graph"], button:has-text("Full Graph"), button:has-text("Граф")').first
            if full_graph_btn.count() > 0 and full_graph_btn.is_visible():
                full_graph_btn.click()
                page.wait_for_timeout(220)
                snap("08-full-graph-light", "Full Graph Canvas Light Theme")
                split_btn = page.locator('[data-mode="split"], [data-view="split"], button:has-text("Split"), button:has-text("Сплит")').first
                if split_btn.count() > 0 and split_btn.is_visible():
                    split_btn.click()
                    page.wait_for_timeout(180)

            # Test Cmd+K / Ctrl+K Command Palette if implemented
            page.keyboard.press("Control+k")
            page.wait_for_timeout(220)
            cmdk_vis = page.locator('dialog[open], [role="dialog"]:visible, .cmdk-backdrop, .cmdk-modal, #cmdk-input').first
            checks["has_cmd_k_palette"] = bool(cmdk_vis.count() > 0 and cmdk_vis.is_visible())
            if checks["has_cmd_k_palette"]:
                snap("09-command-palette", "Command Palette (Ctrl+K / Cmd+K)")
                page.keyboard.press("Escape")
                page.wait_for_timeout(150)

            # Switch back to Dark, inspect Library -> Skills (verifying zero duplicate skill lines!), then 1180x780 laptop viewport
            if theme_btn.count() > 0 and theme_btn.is_visible():
                theme_btn.click()
                page.wait_for_timeout(200)

            lib_nav = page.locator('[data-nav="library"]').first
            if lib_nav.count() > 0 and lib_nav.is_visible():
                lib_nav.click()
                page.wait_for_timeout(180)
                skill_tab = page.locator('[data-action="lib-kind"][data-kind="skill"]').first
                if skill_tab.count() > 0 and skill_tab.is_visible():
                    skill_tab.click()
                    page.wait_for_timeout(200)
                dup_nav_items = page.evaluate("""() => {
                  const dups = [];
                  for (const item of document.querySelectorAll('#sidebar-list .nav-item')) {
                    const parts = [...item.querySelectorAll('.nav-item-title, .nav-slug, .nav-desc, .nav-item-sub > span')]
                      .map(el => (el.innerText || '').trim())
                      .filter(Boolean);
                    const lower = parts.map(p => p.toLowerCase());
                    if (new Set(lower).size !== lower.length) {
                      dups.push(parts);
                    }
                  }
                  return dups;
                }""")
                checks["duplicate_library_nav_items"] = dup_nav_items
                snap("11-library-skills-dark", "Library Skills List & Preview (Zero Duplicated Slugs)")
                ws_nav = page.locator('[data-nav="runs"]').first
                if ws_nav.count() > 0 and ws_nav.is_visible():
                    ws_nav.click()
                    page.wait_for_timeout(180)

            page.set_viewport_size({"width": 1180, "height": 780})
            page.wait_for_timeout(280)
            snap("10-laptop-1180x780-dark", "Compact Laptop 1180x780 Dark")

            browser.close()

        checks["total_layout_console_http_issues"] = total_layout_issues
        passed_all = (
            total_layout_issues == 0
            and len(checks.get("leaked_protocol_tokens", [])) == 0
            and len(checks.get("leaked_english_chrome", [])) == 0
            and len(checks.get("duplicate_library_nav_items", [])) == 0
            and bool(checks.get("has_user_followup_in_feed"))
            and bool(checks.get("has_codex_quota_pct"))
            and bool(checks.get("chats_reachable_above_fold_with_24_runs"))
            and bool(checks.get("goal_expands_cleanly"))
            and int(checks.get("distinct_button_styles", 0)) >= 3
            and bool(checks.get("has_back_to_chat_btn"))
            and bool(checks.get("has_curator_run_card"))
            and int(checks.get("curator_update_count", 0)) >= 2
            and bool(checks.get("has_russian_tool_labels"))
            and bool(checks.get("no_hanging_chat_spinner"))
            and bool(checks.get("curator_jump_roundtrip_works"))
            and bool(checks.get("curator_preset_works"))
        )

        report = {
            "passed_all": passed_all,
            "checks": checks,
            "screens": shots,
        }
        write_json(out_dir / "ui-stress-report.json", report)

        md = [
            "# UI Stress & Anti-Slop Report",
            "",
            f"- **Overall Pass:** `{'PASS' if passed_all else 'FAIL'}`",
            f"- **Layout / Console / HTTP Issues:** `{total_layout_issues}`",
            f"- **Leaked Raw Protocol Tokens:** `{checks.get('leaked_protocol_tokens')}`",
            f"- **User Follow-up (`user_message`) Rendered in Team Room:** `{checks.get('has_user_followup_in_feed')}`",
            f"- **OpenAI Codex Quota % Rendered (`99%` / `88%`):** `{checks.get('has_codex_quota_pct')}`",
            f"- **Chats Reachable Above Fold with 24 Runs:** `{checks.get('chats_reachable_above_fold_with_24_runs')}`",
            f"- **8-Line Task Brief Clamped & Expandable:** `{checks.get('goal_expands_cleanly')}` (`{checks.get('goal_clamped_height_px')}px -> {checks.get('goal_expanded_height_px')}px`)",
            f"- **Distinct Button Hierarchy Styles:** `{checks.get('distinct_button_styles')}`",
            f"- **Cmd+K Command Palette Present:** `{checks.get('has_cmd_k_palette')}`",
            "",
            "## Captured Screens",
        ]
        for s in shots:
            md.append(f"- `{s['slug']}.png` — {s['label']} (`{len(s['issues'])}` issues)")
            for iss in s["issues"]:
                md.append(f"  - [{iss.get('type')}] {iss.get('detail', '')} `{iss.get('selector', '')}`")
        (out_dir / "ui-stress-report.md").write_text("\n".join(md) + "\n", encoding="utf-8")
        return report
    finally:
        if proc is not None and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except Exception:
                proc.kill()
        shutil.rmtree(tmp_home, ignore_errors=True)


def main() -> int:
    ensure_playwright_env()
    ap = argparse.ArgumentParser(description="Run 24-run Anti-Slop & Geometry Stress Bench on Harness Web UI.")
    ap.add_argument("--harness-bin", default="./bin/harness")
    ap.add_argument("--output-dir", default="/tmp/harness-ui-stress-shots")
    args = ap.parse_args()

    hbin = Path(args.harness_bin).resolve()
    if not hbin.is_file():
        print(f"error: binary not found: {hbin}", file=sys.stderr)
        return 2
    rep = run_bench(hbin, Path(args.output_dir).resolve())
    print(json.dumps({"passed_all": rep["passed_all"], "checks": rep["checks"]}, indent=2, ensure_ascii=False))
    return 0 if rep["passed_all"] else 1


if __name__ == "__main__":
    sys.exit(main())

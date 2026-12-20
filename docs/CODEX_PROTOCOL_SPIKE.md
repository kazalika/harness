# Этап 4: Протокольный Spike `codex` (Эмпирическая спецификация для `CodexAdapter`)

**Статус:** Проверено эмпирически на целевой WSL2-машине (`linux/amd64`)  
**Бинарник:** `~/.local/bin/codex` (`codex-cli 0.179.0`, standalone `x86_64-unknown-linux-musl`)
**Авторизация:** `codex login status` → `Logged in using ChatGPT` (`~/.codex/auth.json` непустой, `stored auth mode: chatgpt`)

---

## 1. Итоговые архитектурные решения (`TL;DR` для `CodexAdapter`)

1. **Транспорт сессий (stateless-process-per-turn с персистентным `thread_id` на диске):**
   * **Первый ход новой сессии (`providerSessionID == ""`):** `codex exec --json --skip-git-repo-check ... -` (весь системный конверт `SystemPromptAppend` + `BootstrapBrief` + текст хода передаётся строго через `stdin` и закрывается `EOF`, не упираясь в `ARG_MAX` и не светясь в `ps aux`). Из события `{"type":"thread.started","thread_id":"<UUID>"}` извлекается и сохраняется `ProviderSessionID`.
   * **Последующие ходы и нативный Resume после гибернации (`providerSessionID != ""`):** `codex exec resume <thread_id> --json --skip-git-repo-check ... -` с передачей нового промпта через `stdin`. Память диалога сохраняется на 100%, смена модели на лету (`-m <new_model>`) работает прямо на `exec resume`.
2. **Подключение координационного MCP Harness (`Streamable HTTP` напрямую):**
   * `codex-cli 0.179.0` нативно поддерживает `streamable_http` через `-c`:
     * `-c 'mcp_servers.<name>.url="http://127.0.0.1:<port>/mcp"'`
     * `-c 'mcp_servers.<name>.bearer_token_env_var="HARNESS_AGENT_TOKEN"'` (сам секрет передаётся только через переменную окружения `HARNESS_AGENT_TOKEN` подпроцесса и не попадает в аргументы командной строки!)
     * **КРИТИЧЕСКОЕ ОТКРЫТИЕ СПАЙКА:** `-c 'mcp_servers.<name>.default_tools_approval_mode="approve"'` ОБЯЗАТЕЛЕН! Без него в режиме `approval_policy="never"` (не-`full-auto`) `codex` отклоняет вызовы MCP-инструментов без `readOnlyHint` с ошибкой `"MCP tool call requires approval, but approval policy is never"`. Установка `default_tools_approval_mode="approve"` (плюс MCP `annotations` с `destructiveHint: false, openWorldHint: false` на `/mcp` сервере Harness) гарантирует 100% бесшовное выполнение всех внутренних координационных инструментов `harness` в любом режиме `AutonomyMode`!
3. **Изоляция пользовательского окружения и запрет встроенных субагентов:**
   * При `IsolateGlobalMCP: true`: передаём `--ignore-user-config --ignore-rules --disable hooks` (и на `exec`, и на `exec resume`). Это полностью отсекает пользовательские MCP-серверы, `config.toml` и внешние shell-хуки (`~/.codex/hooks.json`), **сохраняя** ChatGPT OAuth-авторизацию из `CODEX_HOME` (`~/.codex/auth.json`).
   * При `DisableBuiltinSubagents: true`: передаём `--no-subagents` (на `exec`) и `--disable multi_agent --disable multi_agent_v2` (и на `exec`, и на `exec resume`).
4. **Различия флагов `codex exec` vs `codex exec resume`:**
   * `codex exec` принимает `-C <cwd>`, `-s <sandbox_mode>`, `--add-dir <dir>`, `--no-subagents`.
   * `codex exec resume` **НЕ** имеет CLI-флагов `-C`, `-s`, `--add-dir`, `--no-subagents`! Рабочая директория задаётся через `cmd.Dir = cfg.Cwd`, а режим песочницы и дополнительные writable-директории передаются универсально через `-c`:
     * `AutonomyFullAuto` (`full-access`): `--dangerously-bypass-approvals-and-sandbox` (поддерживается **и** в `exec`, **и** в `exec resume`).
     * `AutonomyWorkspaceAuto` / `AutonomySupervised`:
       * На `exec`: `-s workspace-write -c 'approval_policy="never"'` + `--add-dir <dir>` для каждого `ExtraWriteDirs` (`ReadOnlySkillDirs` в `workspace-write` уже доступны на чтение по умолчанию — передавать их в `--add-dir` нельзя, чтобы они оставались read-only!).
       * На `exec resume`: `-c 'sandbox_mode="workspace-write"' -c 'approval_policy="never"'` + `-c 'sandbox_workspace_write.writable_roots=[...]'` (если заданы `ExtraWriteDirs`).

---

## 2. Реальный каталог моделей по подписке ChatGPT (`~/.codex/models_cache.json`)

В `codex-cli 0.179.0` актуальный список доступных моделей кэшируется локально в `~/.codex/models_cache.json` (`visibility: "list"`):

| Slug (`-m`) | Display Name | Priority | Поддерживаемые `model_reasoning_effort` | Назначение |
| :--- | :--- | :---: | :--- | :--- |
| `gpt-6.3-astra` | `GPT-6.3-Astra` | 1 | `low`, `medium`, `high`, `xhigh` (а также `max`, `ultra`, `persistent`) | Флагманская модель (дефолтная в `config.toml` и на сервере); идеально для `frontier` и `reasoning` |
| `gpt-6.2-astra` | `GPT-6.2-Astra` | 2 | `low`, `medium`, `high`, `xhigh` (`max`, `ultra`) | Сложная разработка и архитектура предыдущего поколения |
| `gpt-6.2-sol` | `GPT-6.2-Sol` | 3 | `low`, `medium`, `high`, `xhigh` (`max`, `ultra`) | Быстрая основная рабочая модель для кодинга (`coder`) |
| `gpt-6.1-terra` | `GPT-6.1 Terra` | 5 | `low`, `medium`, `high`, `xhigh` (`max`, `ultra`) | Эффективная мультимодальная и агентная модель |
| `gpt-6.1-sol` | `GPT-6.1-Sol` | 6 | `low`, `medium`, `high`, `xhigh` (`max`, `ultra`) | Кодинг-модель поколения 6.1 |
| `gpt-6-astra` | `GPT-6-Astra` | 7 | `low`, `medium`, `high`, `xhigh` (`max`, `ultra`) | Сложные инженерные задачи (поколение 6.0) |
| `gpt-6-sol` | `GPT-6-Sol` | 8 | `low`, `medium`, `high`, `xhigh` (`max`, `ultra`) | Повседневный кодинг (поколение 6.0) |
| `gpt-6-luna` | `GPT-6-Luna` | 9 | `low`, `medium`, `high`, `xhigh` (`max`) | Быстрая и лёгкая модель для простых задач (`fast`) |
| `gpt-5.6-luna` | `GPT-5.6-Luna` | 12 | `low`, `medium`, `high`, `xhigh` (`max`) | Legacy fast модель |

*Примечание:* `CodexAdapter.ListModels()` динамически читает видимые (`visibility == "list"`) модели из `<CODEX_HOME>/models_cache.json` за 0 токенов и 0 сетевых вызовов, а при отсутствии кэша возвращает встроенный проверенный каталог `DefaultCodexModels()`.

---

## 3. Протокол JSONL-событий (`codex exec --json` / `codex exec resume --json`)

Эмпирически зафиксированный поток stdout JSONL на 2 ходах (`exec` → `exec resume`):

```jsonl
{"type":"thread.started","thread_id":"01a2909e-43fb-7321-956a-d6fd1456dcd1"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I’ll call the harness once.","phase":"commentary"}}
{"type":"item.started","item":{"id":"item_1","type":"tool_call","tool":"exec"}}
{"type":"item.completed","item":{"id":"item_1","type":"tool_call","tool":"exec"}}
{"type":"item.started","item":{"id":"item_3","type":"mcp_tool_call","server":"harness","tool":"ping_tool","arguments":{"code":"42"},"result":null,"error":null,"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_3","type":"mcp_tool_call","server":"harness","tool":"ping_tool","arguments":{"code":"42"},"result":{"content":[{"type":"text","text":"PONG_ACK:42"}]},"error":null,"status":"completed"}}
{"type":"item.completed","item":{"id":"item_4","type":"agent_message","text":"PONG","phase":"final_answer"}}
{"type":"turn.completed","usage":{"input_tokens":31535,"cached_input_tokens":29644,"cache_write_input_tokens":0,"output_tokens":71,"reasoning_output_tokens":0}}
```

При `codex exec resume <thread_id> -m gpt-6.2-sol`:
```jsonl
{"type":"thread.started","thread_id":"01a2909e-43fb-7321-956a-d6fd1456dcd1"}
{"type":"item.completed","item":{"id":"item_0","type":"error","message":"This session was recorded with model `gpt-6.3-astra` but is resuming with `gpt-6.2-sol`...","severity":"warning"}}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"RESUMED:ALBATROSS","phase":"final_answer"}}
{"type":"turn.completed","usage":{"input_tokens":47691,"cached_input_tokens":34508,"cache_write_input_tokens":0,"output_tokens":82,"reasoning_output_tokens":0}}
```

### Таблица маппинга JSONL-событий в `adapter.StreamEvent` и `TurnResult`

1. **`thread.started`**:
   * `ev.thread_id` → сохраняется как `ProviderSessionID` сессии и пишется в `TurnResult.ProviderSessionID`.
2. **`item.started` / `item.updated` / `item.completed`**:
   * `item.type == "reasoning"`: текст (`item.text` или склейка `item.summary_text`) → эмитируется как `StreamThoughtDelta`.
   * `item.type == "agent_message"`:
     * Если `item.phase == "commentary"`: промежуточный комментарий перед вызовом инструментов → эмитируется как `StreamThoughtDelta` (и сохраняется как резервный текст на случай, если ход завершится без `final_answer`).
     * Если `item.phase == "final_answer"` или `item.phase == ""` (или `"partial_answer"`): основной ответ ассистента → эмитируется дельта в `StreamTextDelta` и накапливается в `TurnResult.Text`.
   * Инструментальные `item.type`:
     * `"mcp_tool_call"` (`ToolName: "<server>/<tool>"` или `item.tool`, `ToolKind: "mcp"`, `ToolArgs: item.arguments`)
     * `"command_execution"` (`ToolName: "command_execution"`, `ToolKind: "execute"`, `Title: item.command`, `ToolArgs: {"command": item.command}`)
     * `"file_change"` (`ToolName: "file_change"`, `ToolKind: "edit"`, `ToolArgs: item.changes`)
     * `"tool_call"` / `"dynamic_tool_call"` (`ToolName: item.tool` / `item.name`)
     * `"web_search"` (`ToolName: "web_search"`, `ToolKind: "search"`)
     * На `item.started` (или первом появлении `item.id`) инкрементируется `ToolCallsCount` и эмитируется `StreamToolCall` (`ToolStatus: "running"`). На `item.updated` / `item.completed` эмитируется `StreamToolCallUpdate` (`ToolStatus: "completed"` или `"failed"` при `status == "failed"` / ненулевом `exit_code` / непустом `error`).
   * `item.type == "error"`:
     * Если `item.severity == "warning"` (например, предупреждение о смене модели при `resume`) — **игнорируется как нефатальное предупреждение**.
     * Иначе фиксируется текст ошибки на случай ненулевого кода возврата процесса.
3. **`turn.completed`**:
   * Парсит `usage`:
     * `InputTokens = usage.input_tokens`
     * `CachedReadTokens = usage.cached_input_tokens`
     * `CachedWriteTokens = usage.cache_write_input_tokens`
     * `OutputTokens = usage.output_tokens`
     * `ThoughtTokens = usage.reasoning_output_tokens`
     * `TotalTokens = usage.total_tokens` (если `0`, то `usage.input_tokens + usage.output_tokens`, так как в OpenAI Responses API `cached_input_tokens` уже входит в `input_tokens`, а `reasoning_output_tokens` — в `output_tokens`).
   * Эмитирует `StreamUsageUpdate`, а по завершении `PromptTurn` — `StreamTurnCompleted`.
4. **`turn.failed` / корневой `error`**:
   * Сохраняет сообщение об ошибке (`error.message` / `message`) и возвращает осмысленный `error` из `PromptTurn`.

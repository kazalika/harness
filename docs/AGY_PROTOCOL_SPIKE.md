# Этап 0: Протокольный Spike `agy` (Эмпирическая спецификация для `AgyAdapter`)

**Статус:** Проверено эмпирически на целевой WSL2-машине (`linux/amd64`)  
**Бинарник:** `~/.local/bin/agy` (`Antigravity ACP Server v1.6.0`)
**Go-тулчейн:** `go1.22.2 linux/amd64` (`CGO_ENABLED=0` static build проверен, `gopkg.in/yaml.v3 v3.0.1` закэширован в `GOMODCACHE`)

---

## 1. Итоговое решение (TL;DR для реализации `AgyAdapter`)

1. **Единый основной транспорт для `AgyAdapter` (и для Single Chat, и для Team Runs): `agy acp --stdio`**.
   * Транспорт Б (`agy --no-server --input-format stream-json --output-format stream-json`) **НЕ использовать** как основной: корневой `agy` не поддерживает флаг `--gemini-dir` (невозможно изолировать глобальные MCP/хуки без правки пользовательского `~/.gemini/config/`), не умеет инжектировать per-session `mcpServers`, не поддерживает `systemPrompt.append` и не имеет двустороннего канала подтверждения прав (`request_permission`).
2. **Подключение координационного MCP Harness:** напрямую по **Streamable HTTP** (`http://127.0.0.1:<port>/mcp`) через поле `params.mcpServers` в `session/new` и `session/load` с заголовком `Authorization: Bearer <HARNESS_AGENT_TOKEN>`. Отдельный подпроцесс `harness mcp-stdio` для `agy` **не требуется** (оставить его для будущих stdio-only CLI).
3. **Изоляция глобальных MCP и хуков без потери Google One OAuth (`IsolateGlobalMCP: true`):** запуск `agy acp --stdio --gemini-dir ~/.harness/state/agy-gemini`, где:
   * `~/.harness/state/agy-gemini/antigravity-cli` — **симлинк** на реальный `~/.gemini/antigravity-cli` (сохраняет `antigravity-oauth-token`, его авто-рефреш, `installation_id` и базу `conversations/` для нативного `resume`);
   * `~/.harness/state/agy-gemini/config/mcp_config.json` — содержит `{"mcpServers": {}}` (отсекает глобальные MCP и пользовательские `config/hooks.json`, не трогая файлы пользователя).
4. **Инжекция личности и конверта команды:** нативно через `params._meta.antigravity.systemPrompt.append` в `session/new`, плюс `params.additionalDirectories` для read-only папок staged-скиллов (`0555`/`0444`).
5. **Опрос остатка подписочной квоты:** out-of-band вызов `agy usage --json` (парсинг `command.data.groups[].buckets[]`).

---

## 2. Сравнение транспортов `agy acp` vs `stream-json`

| Критерий | Транспорт А: `agy acp --stdio` | Транспорт Б: `agy --no-server --input-format stream-json` |
| :--- | :--- | :--- |
| **Протокол** | Двунаправленный JSON-RPC 2.0 поверх `stdin`/`stdout` | Однонаправленный NDJSON (`stdin` -> `stdout`) |
| **Per-session инжекция MCP (`mcpServers`)** | **Да** (и Streamable HTTP с `headers`, и `stdio` с `env`) | **Нет** (только глобальный `~/.gemini/config/mcp_config.json`) |
| **Изоляция глобальных MCP (`--gemini-dir`)** | **Да** (`agy acp --gemini-dir <dir>` работает с сохранением OAuth) | **Нет** (`flags provided but not defined: -gemini-dir`) |
| **Дополнение системного промпта** | **Да** (`_meta.antigravity.systemPrompt.append` в `session/new`) | **Нет** (приходится склеивать с пользовательским сообщением) |
| **Per-session `additionalDirectories`** | **Да** (`params.additionalDirectories` в `session/new` + `--add-dir`) | Только CLI-флаг `--add-dir` на весь процесс |
| **Интерактивный перехват прав (`autonomy`)** | **Да** (сервер шлёт JSON-RPC `session/request_permission`, демон мгновенно отвечает `allow`/`deny` или ждёт Web UI) | **Нет** (`permission_mode: "request-review"` без RPC-канала подтверждения; требует `--dangerously-skip-permissions` или статический `--settings`) |
| **Смена модели / `thought_level` / `mode` на лету** | **Да** (`session/set_model`, `session/set_mode`, `session/set_config_option`) | **Нет** (задаётся только флагами при старте процесса) |
| **Нативный Resume после гибернации** | **Да** (`session/load` / `session/resume` по `sessionId`) | **Да** (`--conversation <conversation_id>`) |
| **Метрики токенов и заполнения окна 1M** | **Да** (`usage` в ответе `session/prompt` + `used`/`size` в `usage_update`) | **Да** (`usage` в `step_update` и `result`) |
| **Автозаголовок чата** | **Да** (`session_info_update` присылает готовый `title`) | **Нет** |

---

## 3. Модели (`agy models`) и нормализация `Model` + `Effort`

### 3.1. Точный вывод `agy models`
При неинтерактивном вызове (`stdout` без TTY; спиннер `Fetching available models...` пишется в `stderr`) `agy models` выводит **TSV (`<modelId>\t<displayName>`)**:

```text
gemini-4-neon-high	Gemini 4 Neon (High)
gemini-4-neon-xhigh	Gemini 4 Neon (XHigh)
gemini-4-neon-medium	Gemini 4 Neon (Medium)
gemini-4-neon-low	Gemini 4 Neon (Low)
gemini-4-carbon-medium	Gemini 4 Carbon (Medium)
gemini-4-carbon-high	Gemini 4 Carbon (High)
gemini-4-carbon-low	Gemini 4 Carbon (Low)
gemini-4-hydrogen-high	Gemini 4 Hydrogen (High)
gemini-4-hydrogen-xhigh	Gemini 4 Hydrogen (XHigh)
gemini-4-hydrogen-medium	Gemini 4 Hydrogen (Medium)
gemini-4-hydrogen-low	Gemini 4 Hydrogen (Low)
gemini-pro-orchestrator-neon	Orchestrator (Neon)
gemini-pro-orchestrator	Orchestrator (Carbon)
claude-opus-5-5-low	Claude Opus 5.5 (Low)
claude-opus-5-5-medium	Claude Opus 5.5 (Medium)
claude-opus-5-5-high	Claude Opus 5.5 (High)
claude-sonnet-5-5-low	Claude Sonnet 5.5 (Low)
claude-sonnet-5-5-medium	Claude Sonnet 5.5 (Medium)
claude-sonnet-5-5-high	Claude Sonnet 5.5 (High)
```

> **Совет для `AgyAdapter.ListModels()`:** можно парсить `agy models`, но при живом ACP-соединении ответ `session/new` **уже возвращает** структурированный JSON со списком `models.availableModels` и раздельными `configOptions` (`model` + `thought_level`).

### 3.2. Правила маппинга `Model` и `Effort` из `harness.yaml` в `agy`
В `ARCHITECTURE.md` (§4.1) профили используют человекочитаемые имена (`"Gemini 4 Hydrogen"`, `effort: low`). В `agy` базовые ID моделей и уровни размышления (`thought_level`) устроены так:

* **Базовые `model` ID (в `configOptions[id="model"]`):**
  * `"Gemini 4 Neon"` / `"neon"` -> `gemini-4-neon` (поддерживает `low`, `medium`, `high`, `xhigh`)
  * `"Gemini 4 Carbon"` / `"carbon"` -> `gemini-4-carbon` (поддерживает `low`, `medium`, `high`; **нет `xhigh`!**)
  * `"Gemini 4 Hydrogen"` / `"hydrogen"` -> `gemini-4-hydrogen` (поддерживает `low`, `medium`, `high`, `xhigh`)
  * `"Orchestrator (Neon)"` -> `gemini-pro-orchestrator-neon` (без суффикса effort)
  * `"Orchestrator (Carbon)"` -> `gemini-pro-orchestrator` (без суффикса effort)
  * `"Claude Opus 5.5"` -> `claude-opus-5-5` (`low`, `medium`, `high`)
  * `"Claude Sonnet 5.5"` -> `claude-sonnet-5-5` (`low`, `medium`, `high`)
* **Допустимые уровни `thought_level` в ACP:** `"low" | "medium" | "high" | "xhigh"`.
  * Если в конфиге Harness указано `effort: none` -> маппить в `"low"`.
  * Если указано `effort: max` -> маппить в `"xhigh"` (а для `carbon` и `claude-*` ограничивать сверху до `"high"`).
* Если вызвать `session/set_model` с комбинированным слагом (например, `{"sessionId": sid, "modelId": "gemini-4-hydrogen-low"}`), `agy acp` **атомарно обновляет сразу оба параметра**: `configOptions["model"] = "gemini-4-hydrogen"` и `configOptions["thought_level"] = "low"`.

---

## 4. Точная JSON-схема `agy usage --json`

Команда: `~/.local/bin/agy usage --json` (код возврата `0`, `stdout` — один JSON-объект).

### Реальный проверенный ответ:
```json
{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "Gemini Models\tWeekly Limit Remaining\t32%\t2026-12-18T22:06:21Z\nGemini Models\tFive Hour Limit Remaining\t98%\t2026-12-18T01:55:00Z\nClaude and GPT models\tWeekly Limit Remaining\t100%\t\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t\n",
  "duration_seconds": 0,
  "num_turns": 0,
  "usage": {
    "input_tokens": 0,
    "output_tokens": 0,
    "thinking_tokens": 0,
    "cache_read_tokens": 0,
    "total_tokens": 0
  },
  "command": {
    "name": "usage",
    "data": {
      "description": "Within each group, models share a weekly limit and a 5-hour limit...",
      "groups": [
        {
          "name": "Gemini Models",
          "description": "Models within this group: Gemini 4 Neon, Gemini 4 Carbon, Gemini 4 Hydrogen, Orchestrator (Neon), Orchestrator (Carbon)",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "description": "You have used some of your weekly limit, it will fully refresh in 1 day.",
              "window": "weekly",
              "remaining_fraction": 0.324869841337204,
              "reset_time": "2026-12-18T22:06:21Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "description": "You have used some of your 5-hour limit, it will fully refresh in 4 hours, 9 minutes.",
              "window": "5h",
              "remaining_fraction": 0.9849085807800293,
              "reset_time": "2026-12-18T01:55:00Z"
            }
          ]
        },
        {
          "name": "Claude and GPT models",
          "description": "Models within this group: Claude Opus 5.5, Claude Sonnet 5.5",
          "buckets": [
            {
              "id": "3p-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 1
            },
            {
              "id": "3p-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 1
            }
          ]
        }
      ]
    }
  }
}
```

### Важные нюансы парсинга в Go:
1. `remaining_fraction` — это `float64` в диапазоне **`[0.0 .. 1.0]`** (не проценты `0..100`!). Для сверки с `budgets.min_quota_remaining_pct` (например, `10`) умножать на `100.0`: `bucket.RemainingFraction * 100.0 < float64(minPct)`.
2. `reset_time` (RFC3339) **отсутствует в JSON (`omitempty`)**, если бакет не расходовался (`remaining_fraction == 1`). Поле в Go-структуре должно быть `ResetTime string` (парсить через `time.Parse(time.RFC3339, b.ResetTime)` только если `b.ResetTime != ""`).
3. Стабильные ID бакетов: `"gemini-5h"`, `"gemini-weekly"`, `"3p-5h"`, `"3p-weekly"`. Проверять квоту нужно по группе используемой модели (`claude-*` -> `3p-*`, `gemini-*` -> `gemini-*`), беря `min(5h, weekly)`.

---

## 5. Спецификация Транспорта А: `agy acp --stdio`

### 5.1. Флаги запуска и изоляция глобальных MCP
```bash
~/.local/bin/agy acp \
  --stdio \
  --gemini-dir /home/<user>/.harness/state/agy-gemini
  # Опционально: --sandbox (включает терминальную песочницу самого agy)
```

**Устройство изолированной папки `~/.harness/state/agy-gemini/` (проверено эмпирически):**
1. Симлинк `~/.harness/state/agy-gemini/antigravity-cli -> ~/.gemini/antigravity-cli`.
   * Внутри `~/.gemini/antigravity-cli` лежат `antigravity-oauth-token`, `installation_id`, `settings.json` и `conversations/`. Благодаря симлинку авторизация Google One (`Google AI Ultra` / `Pro`) и сохранение истории сессий работают прозрачно, включая фоновое обновление OAuth-токена.
2. Директория `~/.harness/state/agy-gemini/config/` с файлом `mcp_config.json`:
   ```json
   {"mcpServers": {}}
   ```
   * Эмпирически подтверждено: без подмены `--gemini-dir` процесс `agy acp` при каждом `session/new` читает `<gemini-dir>/config/mcp_config.json` и спавнит все глобальные MCP пользователя (а также подтягивает `<gemini-dir>/config/hooks.json`). С изолированным `--gemini-dir` глобальные MCP **не спавнятся** (`0` утечек), а файлы пользователя в `~/.gemini/config/` остаются нетронутыми.
3. Примечание про `--include-default-customizations=false`: встроенные slash-команды `agy` (`/swarm`, `/teamwork`, `/boost` и др.) всё равно приходят в `available_commands_update`, поэтому запрет на вызов внутренних субагентов (`invoke_subagent`, `swarm`, `run_workflow`) нужно обеспечивать сочетанием системного промпта (`systemPrompt.append`) и перехвата `session/request_permission` / мониторинга `tool_call`.

---

### 5.2. Критические особенности JSON-RPC 2.0 в `agy acp` (Go Gotchas!)

1. **Тип поля `id` в JSON-RPC сообщениях:**
   * В запросах `client -> server` можно отправлять целочисленный `id` (`1, 2, 3`).
   * Входящие запросы **`server -> client`** (например, `session/request_permission`) приходят со **строковым `id` (`"id": "1"`)**!
   * **Обязательное правило для Go:** в общей структуре `RPCMessage` поле `ID` **должно быть `json.RawMessage`**, и при ответе на `session/request_permission` оно должно возвращаться байт-в-байт (`"id": "1"`), иначе `agy` не сопоставит ответ со своим ожидающим промисом!
2. **Совместимость HTTP `/mcp` эндпоинта демона Harness:**
   * При подключении HTTP MCP сервера во время `session/new` клиент `antigravity-client` **перед** стандартным `initialize` отправляет нестандартный JSON-RPC запрос `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{...}}`.
   * Эмпирически проверено: если HTTP `/mcp` сервер возвращает HTTP `200 OK` со стандартной ошибкой JSON-RPC `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}`, `agy` штатно продолжает рукопожатие (`initialize` -> `notifications/initialized` -> `tools/list` -> `tools/call`).
   * На JSON-RPC уведомления без `id` (`notifications/initialized`, `notifications/roots/list_changed`) HTTP `/mcp` должен отвечать **`202 Accepted`** с пустым телом.
   * На `GET /mcp` (попытка открыть фоновый SSE-стрим) при отсутствии серверных push-уведомлений отвечать **`405 Method Not Allowed`**.

---

### 5.3. Шаг 1: `initialize`

**Запрос (`client -> agy`):**
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {
    "protocolVersion": 1,
    "clientCapabilities": {},
    "clientInfo": { "name": "harness", "version": "0.1.0" }
  }
}
```
*(Примечание: не передавайте `clientCapabilities.fs` или `clientCapabilities.terminal`, если хотите, чтобы `agy` выполнял чтение/запись файлов и команды своими встроенными инструментами напрямую, а не проксировал их обратно в ACP-клиент.)*

**Ответ (`agy -> client`, сокращённо):**
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "result": {
    "protocolVersion": 1,
    "agentCapabilities": {
      "loadSession": true,
      "sessionCapabilities": {
        "resume": {},
        "close": {},
        "load": {},
        "list": {},
        "additionalDirectories": {},
        "fork": {}
      },
      "mcpCapabilities": { "http": true },
      "_meta": {
        "antigravity": {
          "tier": true,
          "systemPrompt": { "append": true },
          "autoReview": true,
          "turnUsage": true
        }
      }
    },
    "agentInfo": { "name": "Antigravity ACP Server", "version": "1.6.0" }
  }
}
```

---

### 5.4. Шаг 2: `session/new` (с HTTP MCP, `additionalDirectories` и `systemPrompt.append`)

**Запрос (`client -> agy`):**
```json
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "session/new",
  "params": {
    "cwd": "/path/to/workspace",
    "additionalDirectories": [
      "/home/user/.harness/state/runs/run_01/agents/coder/skills"
    ],
    "mcpServers": [
      {
        "type": "http",
        "name": "harness",
        "url": "http://127.0.0.1:4700/mcp",
        "headers": [
          { "name": "Authorization", "value": "Bearer <HARNESS_AGENT_TOKEN>" }
        ]
      }
    ],
    "_meta": {
      "antigravity": {
        "systemPrompt": {
          "append": "<Persona + Team Topology Rules + Allowed Skills Index>"
        }
      }
    }
  }
}
```
*(Для `stdio` MCP формат элемента `mcpServers`: `{"name": "harness", "command": "/path/to/harness", "args": ["mcp-stdio"], "env": [{"name": "HARNESS_AGENT_TOKEN", "value": "..."}]}` — также проверен и работает, но `type: "http"` предпочтительнее, так как экономит лишний процесс.)*

**Ответ (`agy -> client`):**
Возвращает:
* `result.sessionId` (UUID, например `"929f3a7a-7c3a-4d12-81a6-c80c680a0578"` — сохранять как `ProviderSessionID`!).
* `result.models` (`currentModelId: "gemini-4-neon-high"`, `availableModels: [...]`).
* `result.modes` (`currentModeId: "default"`, `availableModes`: `"default"`, `"accept-edits"`, `"auto"`, `"plan"`).
* `result.configOptions`: три селектора с `id`: `"model"`, `"thought_level"`, `"mode"`.
* `result._meta.antigravity.tier`: `{"name": "Google AI Ultra", "id": "g1-ultra-tier", "upgradeUri": ""}` (отлично подходит для `harness doctor`!).

---

### 5.5. Шаг 3: Установка модели, `thought_level` и режима (`mode`)

Сразу после `session/new` **(и обязательно повторно после каждого `session/load` / `session/resume`!)**:

```json
{"jsonrpc":"2.0","id":3,"method":"session/set_model","params":{"sessionId":"<sid>","modelId":"gemini-4-hydrogen-low"}}
{"jsonrpc":"2.0","id":4,"method":"session/set_mode","params":{"sessionId":"<sid>","modeId":"auto"}}
```
Либо раздельно через `session/set_config_option`:
```json
{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"<sid>","configId":"model","value":"gemini-4-hydrogen"}}
{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"<sid>","configId":"thought_level","value":"low"}}
{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"<sid>","configId":"mode","value":"auto"}}
```

> **КРИТИЧЕСКАЯ НАХОДКА (Гибернация / `session/load` & `session/resume`):**  
> Эмпирически обнаружено, что при возобновлении сохранённой сессии в новом процессе `agy acp` через `session/load` или `session/resume` (`{"sessionId": "<sid>", "cwd": "...", "mcpServers": [...]}`) сессия успешно загружается, **но `currentModelId` и `currentModeId` сбрасываются на дефолтные `"gemini-4-neon-high"` и `"default"`!**  
> Поэтому `AgyAdapter.StartSession` при `ResumeProviderSessionID != ""` **обязан**:
> 1. Передать актуальные `cwd`, `additionalDirectories` и `mcpServers` в `session/load` (или `session/resume`);
> 2. Немедленно вызвать `session/set_model` (или `session/set_config_option`) и `session/set_mode` перед отправкой `session/prompt`!

---

### 5.6. Шаг 4: Выполнение хода (`session/prompt`), стриминг `session/update` и перехват прав

**Запрос (`client -> agy`):**
```json
{
  "jsonrpc": "2.0",
  "id": 6,
  "method": "session/prompt",
  "params": {
    "sessionId": "929f3a7a-7c3a-4d12-81a6-c80c680a0578",
    "prompt": [
      { "type": "text", "text": "[Role: coder | Budget left: 18 turns]\nПроверь гипотезу..." }
    ]
  }
}
```

**Поток событий от `agy` во время хода:**

1. **Автозаголовок сессии (`session_info_update`)** *(удобно для Single Chat)*:
   ```json
   {
     "jsonrpc": "2.0",
     "method": "session/update",
     "params": {
       "sessionId": "929f3a7a-7c3a-4d12-81a6-c80c680a0578",
       "update": { "sessionUpdate": "session_info_update", "title": "Ping Tool Function Call" }
     }
   }
   ```
2. **Мысли и текст модели (`agent_thought_chunk`, `agent_message_chunk`):**
   ```json
   {
     "jsonrpc": "2.0",
     "method": "session/update",
     "params": {
       "sessionId": "929f3a7a-7c3a-4d12-81a6-c80c680a0578",
       "update": {
         "sessionUpdate": "agent_message_chunk",
         "content": { "type": "text", "text": "PONG [SYS_OK]" },
         "messageId": "step-3"
       }
     }
   }
   ```
3. **Вызовы инструментов (`tool_call` -> `tool_call_update`):**
   * Увеличивать счётчик `budgets.max_tool_calls` на каждый уникальный `toolCallId` в `sessionUpdate == "tool_call"`.
   * Обратите внимание: вызов MCP-инструмента отражается как `"name": "call_mcp_tool"` с полями `args.ServerName` (`"harness"`), `args.ToolName` (`"team_send"`, `"board_write_artifact"` и т.д.) и `args.Arguments`.
4. **Запрос разрешения от сервера к клиенту (`session/request_permission`):**
   ```json
   {
     "jsonrpc": "2.0",
     "id": "1",
     "method": "session/request_permission",
     "params": {
       "sessionId": "929f3a7a-7c3a-4d12-81a6-c80c680a0578",
       "toolCall": {
         "sessionUpdate": "tool_call",
         "toolCallId": "call_15300369205698505936",
         "name": "call_mcp_tool",
         "args": {
           "Arguments": { "msg": "1" },
           "ServerName": "harness",
           "ToolName": "ping_tool"
         },
         "status": "pending",
         "kind": "execute",
         "title": "MCP Tool ping_tool"
       },
       "options": [
         { "optionId": "allow", "name": "Allow", "kind": "allow_once" },
         { "optionId": "deny", "name": "Deny", "kind": "reject_once" }
       ]
     }
   }
   ```
   **Ответ демона Harness (`client -> agy`, сохраняя строковый `"id": "1"`):**
   ```json
   {
     "jsonrpc": "2.0",
     "id": "1",
     "result": {
       "outcome": {
         "outcome": "selected",
         "optionId": "allow"
       }
     }
   }
   ```
5. **Обновление контекстного окна и токенов (`usage_update`):**
   ```json
   {
     "jsonrpc": "2.0",
     "method": "session/update",
     "params": {
       "sessionId": "929f3a7a-7c3a-4d12-81a6-c80c680a0578",
       "update": {
         "sessionUpdate": "usage_update",
         "used": 10560,
         "size": 1048576,
         "_meta": {
           "antigravity": {
             "turnUsage": {
               "inputTokens": 12732,
               "outputTokens": 175,
               "cachedReadTokens": 8149,
               "cachedWriteTokens": 0,
               "thoughtTokens": 128,
               "totalTokens": 21056
             }
           }
         }
       }
     }
   }
   ```
6. **Финальный ответ `session/prompt` (`agy -> client`):**
   ```json
   {
     "jsonrpc": "2.0",
     "id": 6,
     "result": {
       "stopReason": "end_turn",
       "usage": {
         "inputTokens": 12732,
         "outputTokens": 175,
         "cachedReadTokens": 8149,
         "cachedWriteTokens": 0,
         "thoughtTokens": 128,
         "totalTokens": 21056
       }
     }
   }
   ```

### 5.7. Маппинг режимов автономии Harness (`AutonomyMode`) на `agy acp`

| Режим Harness | ACP `mode` | Политика обработчика `session/request_permission` в демоне Harness |
| :--- | :--- | :--- |
| **Общее правило (все режимы)** | — | 1) Если `toolCall.name == "call_mcp_tool"` и `args.ServerName == "harness"` -> **мгновенно `optionId: "allow"`**.<br>2) В командном `Run`: если `toolCall.name` in `{"invoke_subagent", "define_subagent", "swarm", "run_workflow"}` -> **мгновенно `optionId: "deny"`** (защита от скрытого размножения субагентов!). |
| `supervised` | `"default"` | Переводить агента в `waiting_approval` (освобождая семафор `max_concurrency`), отправлять SSE-событие в Web UI и отвечать `"allow"` / `"deny"` по решению человека. |
| `workspace-auto` (`unattended: false`) | `"auto"` (или `"accept-edits"` для `readonly`?). *Для `workspace_access: readonly` ставить `"default"` и авто-отклонять `write_file`/`edit_file`!* | Правки и безопасные команды внутри `cwd` одобряются `agy` в режиме `"auto"`; внешние запросы `request_permission` уходят в Web UI. |
| `workspace-auto` (`unattended: true`) | `"auto"` (+ `--sandbox`) | Любой внешний `session/request_permission` (кроме MCP `"harness"`) **немедленно получает `optionId: "deny"`** — ночной прогон гарантированно не зависнет до утра! |
| `full-auto` | `"auto"` | Автоматически возвращать `optionId: "allow"` на все `session/request_permission` (кроме запрещённых внутренних субагентов в командном режиме). |

> **Отмена хода (`Interrupt` / `Wrap Up Now`):** отправить JSON-RPC уведомление `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"<sid>"}}`. Если через `3s` `session/prompt` не завершился — гасить группу процессов (`SIGTERM` -> `-pgid` -> `3s` -> `SIGKILL`).

---

## 6. Справочно: Транспорт Б (`stream-json`) и найденные подводные камни

Если когда-либо потребуется одноразовый скриптовый запуск `stream-json`, учитывайте две критические особенности:
1. **Ловушка флага `-p`:** в `agy` флаг `-p` (`--print`) принимает строковый аргумент! Вызов `agy -p --no-server ...` падает с ошибкой `Error: -p took "--no-server" as its prompt`. При `--input-format stream-json` флаг `-p` нужно **опускать**:
   ```bash
   agy --no-server --input-format stream-json --output-format stream-json \
     --model gemini-4-hydrogen-low --mode auto [--conversation <uuid>]
   ```
2. **Формат NDJSON на `stdin`:** строго требуется поле `"event": "user"`:
   ```json
   {"event": "user", "message": {"content": "Reply with the single word PONG."}}
   ```
3. **События NDJSON на `stdout`:**
   * `{"event":"init","conversation_id":"<uuid>","init":{"model":"gemini-4-hydrogen-low","cwd":"...","tools":[...],"permission_mode":"request-review"}}`
   * `{"event":"step_update","step_update":{"conversation_id":"<uuid>","step_index":0,"state":"DONE","step_type":"user_input"}}`
   * `{"event":"step_update","step_update":{"conversation_id":"<uuid>","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"PONG"}}`
   * `{"event":"step_update","step_update":{"conversation_id":"<uuid>","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"\n","duration_seconds":1.78,"usage":{"input_tokens":10645,"output_tokens":26,"thinking_tokens":23,"cache_read_tokens":0,"total_tokens":10671}}}`
   * `{"event":"result","result":{"conversation_id":"<uuid>","status":"SUCCESS","response":"PONG\n","duration_seconds":1.81,"num_turns":1,"usage":{...}}}`

---

## 7. Готовность Go-тулчейна для Этапа 1

* Установлен **`go1.22.2 linux/amd64`**, статическая компиляция `CGO_ENABLED=0 go build` создаёт чистый статический ELF-бинарник (`statically linked`).
* `GOPROXY=https://proxy.golang.org,direct` доступен (при вызове `go get` / `go mod tidy` с `BypassSandbox: true`).
* Пакет **`gopkg.in/yaml.v3 v3.0.1`** успешно скачан в `~/go/pkg/mod` и готов к использованию внутри песочницы на Этапе 1 без лишних сетевых обращений.

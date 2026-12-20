# Harness: Техническая архитектура мультиагентной платформы

**Версия:** v2.0 (После независимого архитектурного ревью и ревью куратора)  
**Целевые ОС:** Linux, Windows WSL2, macOS (`amd64` / `arm64`)  
**Приоритет провайдеров:** Подписочные CLI-рантаймы (`agy` в MVP → `codex` → `claude` и любые ACP-совместимые CLI)  
**Журнал ревью:** см. [ARCHITECTURE_REVIEW.md](./ARCHITECTURE_REVIEW.md)

---

## 1. Назначение и продуктовая философия

**Harness** — переносимая локальная платформа (единый CLI + локальный демон + встроенный Web UI) для работы с ИИ-моделями через **оплаченные подписки пользователя** (Google One / Antigravity `agy`, ChatGPT Plus/Pro / `codex`, Claude Pro/Max / `claude` и др.), без необходимости платить за raw API по токенам.

Платформа объединяет два режима работы в одной модели исполнения:
1. **Ежедневное окно одиночного чата (Single Chat):** быстрый диалог с любой моделью из подключённых подписок, с возможностью на лету менять модель/провайдера, подключать «личность» (Persona) и «скиллы» (Skills), работать в любой папке проекта или в чистом пространстве без проекта, а при разрастании задачи — в один клик передать контекст чата полноценной команде (**Promote to Team**).
2. **Конструктор и рантайм команд (Team Runs):** объединение произвольных личностей, моделей и скиллов в граф взаимодействующих агентов с целью (`goal`), условием завершения и бюджетом (по времени, шагам и квоте). Пользователь может общаться с любым участником команды по ходу работы или просто наблюдать за их автономным взаимодействием до получения финального отчёта.

Никакие частные сценарии (продуктовая разработка, ночной `autoresearch`, инфраструктурный аудит, дизайн, подбор оптимальной конфигурации самой команды, использование `git worktree`) **не зашиты жёстко в ядро**. Они выражаются комбинацией четырёх примитивов: **Persona + Skills + Team Topology + Run Policy**.

---

## 2. Ключевые архитектурные решения

### 2.1. Стек: Go 1.22+ (`CGO_ENABLED=0`) + единый бинарник со встроенным Web UI
* **Отказ от Node.js / Bun в рантайме:** на практике между WSL2, Linux и macOS постоянно возникает рассинхрон версий Node (например, на текущей WSL-машине установлен старый `node v18.19.1`, отсутствуют `bun` и `pnpm`), проблемы с `nvm`/`pyenv` путями в неинтерактивных подпроцессах и поломки нативных аддонов (`better-sqlite3`).
* **Выбор стека:**
  * **Бэкенд, CLI и MCP-мост:** чистый **Go (`CGO_ENABLED=0`)** без внешних системных зависимостей. Один статический бинарник `harness` (~12–15 МБ), мгновенно кросс-компилируемый под `linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64`.
  * **Хранилище:** файловая система (Markdown + YAML для конфигов, append-only `events.jsonl` с монотонным `seq` для истории и состояния сессий). Идеально дружит с Git и прозрачно отлаживается стандартными утилитами.
  * **Web UI:** вшивается в бинарник через `//go:embed`. В MVP — сфокусированный интерфейс из **2 главных экранов** (**Chat** и **Team Room** + панель истории запусков) без раздутого визуального конструктора графов; при необходимости сборки TypeScript/JSX на этапе разработки используется чистый Go-пакет `esbuild` (`go generate`), не требующий установки Node.js.

### 2.2. Права и безопасность: открытое чтение, но жёсткие системные предохранители
* **Чтение файлов не ограничивается искусственно:** отбирать `read_file` у «руководителя» или «аналитика» неэффективно — фокус внимания роли задаётся инструкцией в `Persona`.
* **Жёсткие системные гарантии там, где промпты не спасают:**
  1. **Режимы автономии (`autonomy`):**
     * `supervised` — чувствительные действия запрашивают подтверждение в Web UI (при этом ожидающий агент **освобождает слот параллелизма** `max_concurrency`).
     * `workspace-auto` (дефолт для команд) — песочница CLI разрешает запись внутри рабочей папки сессии; если при ночном прогоне (`unattended: true`) CLI всё же запрашивает внешнее разрешение, демон **немедленно возвращает `deny` с пояснением**, чтобы агент адаптировался, а не завис до утра.
     * `full-auto` — явный opt-in пользователя для доверенных окружений и внешних операций (например, деплой/SSH по скиллу).
  2. **Изолированная выдача скиллов (Ephemeral Read-Only Skill Staging):** каноническая папка `~/.harness/skills` **никогда** не передаётся в `--add-dir` (так как `--add-dir` в песочницах CLI даёт право записи и открыл бы путь к перезаписи скриптов чужих скиллов). Для каждого агента демон копирует **только назначенные ему скиллы** в `state/runs/<run_id>/agents/<agent_id>/skills/` с правами `0555`/`0444` (read/execute-only) и проверкой целостности.
  3. **Криптографическая идентичность агента на шине:** каждый участник получает уникальный одноразовый токен `HARNESS_AGENT_TOKEN`, поэтому кодер с bash-доступом не может подделать вызов от имени `lead` и досрочно вызвать `team_complete_run`.

### 2.3. Архитектура бережного расхода подписочных квот (Quota & Token Economy)
Каждый CLI (`agy`, `codex`, `claude`) — это тяжёлый агентный рантайм со своим Language Server, авто-компактизацией и десятками внутренних вызовов модели на один внешний промпт. Чтобы не сжечь 5-часовое окно подписки за полчаса и не съесть всю RAM:

1. **Управление жизненным циклом контекста (`session_scope`):**
   * `persistent` — контекст сохраняется между ходами (удобно для `lead`, `architect` и одиночного чата).
   * `per_cycle` / `reset_every_n_turns` — сессия пересоздаётся с чистым контекстом на каждый новый цикл/гипотезу, читая состояние из артефактов (`lab-notebook.md`, `spec.md`) и Git. Это **устраняет квадратичный рост токенов $O(N^2)$** и потерю инструкций личности после авто-компактизации на многочасовом `autoresearch`.
2. **Гибернация спящих процессов (`Idle Session Hibernation`):** параллельный запуск 5 экземпляров `agy` держит в памяти 5 Language Server (~2–4 ГБ RAM). Демон ограничивает число живых процессов (`max_active_processes`, по умолчанию `2–3`): когда агент переходит в `idle`, демон сохраняет его `ProviderSessionID`, гасит OS-процесс и прозрачно возобновляет сессию (`resume`) при следующем входящем сообщении.
3. **Запрет скрытого размножения внутренних субагентов CLI:** системный конверт явно запрещает воркерам команды вызывать встроенные субагенты самого CLI (`invoke_subagent` / `Task`), направляя всю делегацию через управляемую шину `team_*`, а бюджет считает не только внешние ходы (`turns`), но и внутренние `tool_calls` + реальный остаток квоты через **`agy usage --json`**.
4. **Батчинг входящих (Inbox Coalescing) с приоритетом человека:** сообщения, пришедшие занятому агенту (или в окно дебаунса `1000 мс`), склеиваются в один ход. Сообщения от живого пользователя имеют приоритет `HIGH` и доставляются вне очереди (с опцией `Interrupt current turn`).
5. **Артефакты по ссылке + Progressive Disclosure скиллов:** `team_send` ограничен `4000` символами (всё крупное пишется через `board_write_artifact`), а в стартовый промпт инжектируются только `name`, `description` и путь к `SKILL.md` выбранных скиллов.

### 2.4. Zero Repo Pollution и безопасная параллельная работа с файлами
* Harness **никогда не создаёт `.agents/`, `AGENTS.md`, `.claude/` или `.worktrees/` внутри целевого репозитория пользователя**.
* **Опциональные управляемые `git worktree` + автоматическая RW/RO синхронизация:**
  * Использование `worktree` **не обязательно**: по умолчанию участники работают в режиме `workspace_mode: shared` (подходит для любых папок, включая не-git проекты).
  * Если в `Persona` или `Team` выбран `workspace_mode: worktree` (или агент с соответствующим правом вызывает `team_create_worktree` для проверки гипотезы в `autoresearch`), **сам демон Harness** (вне песочницы агента!) создаёт изолированный worktree в `~/.harness/state/runs/<run_id>/worktrees/<name>` и запускает агента в нём, а по завершении чистит или оставляет ветку-кандидат.
  * Для агентов, делящих **одну и ту же папку** (`workspace_mode: shared`), планировщик держит **Readers-Writer Lock на путь `Cwd`** (по атрибуту роли `workspace_access: readonly | readwrite`): два ревьюера (`readonly`) работают параллельно, агенты в разных `worktree` работают параллельно, но пишущий агент (`readwrite`) никогда не дерётся за `.git/index.lock` и не отдаёт ревьюеру наполовину перезаписанный файл.

---

## 3. Общая схема и устройство `$HARNESS_HOME`

```mermaid
flowchart TB
    subgraph Clients["Клиенты пользователя"]
        WebUI["Web UI (127.0.0.1:4700)\nChat + Team Room"]
        CLI["CLI (harness chat / run / bench)"]
    end

    subgraph Daemon["Harness Daemon (Go single binary, 127.0.0.1:4700)"]
        HTTP["Unified Loopback HTTP Server\nREST + SSE (Last-Event-ID) + /mcp"]
        Sched["Event-Sourced Scheduler\nBudgets, RW-Locks, Hibernation"]
        Hydrate["Portable Context Hydrator\n(Cross-provider switch & recovery)"]
        Store["Filesystem Store (~/.harness/)"]
    end

    subgraph Workers["Управляемые процессы CLI (Process Groups)"]
        AGY["agy (acp / stream-json)\n+ HARNESS_AGENT_TOKEN"]
        CDX["codex (Phase 2)\n+ HARNESS_AGENT_TOKEN"]
    end

    WebUI <-->|"REST + SSE"| HTTP
    CLI <-->|"REST + SSE"| HTTP
    HTTP <--> Sched
    Sched <--> Hydrate
    Sched <--> Store
    Sched <-->|"JSON-RPC / NDJSON stdio"| AGY
    Sched <-->|"JSON-RPC / NDJSON stdio"| CDX
    AGY <-->|"Streamable HTTP /mcp\nили harness mcp-stdio -> HTTP"| HTTP
    CDX <-->|"harness mcp-stdio -> HTTP"| HTTP
```

> **Упрощение IPC (единый транспорт):** вместо отдельного Unix domain socket сервера (который на macOS в `$TMPDIR` легко упирается в жёсткий лимит ядра Darwin `sun_path <= 104 байта`) демон использует **один локальный HTTP-сервер на `127.0.0.1`**. Бэкенды с поддержкой Streamable HTTP MCP (включая `agy`) могут подключаться к `http://127.0.0.1:<port>/mcp` напрямую с заголовком `Authorization: Bearer <HARNESS_AGENT_TOKEN>`, а для stdio-only CLI бинарник `harness mcp-stdio` работает тонким stateless-прокси `stdio <-> HTTP loopback`.

### Структура директорий (Git-синхронизация между WSL, Linux и macOS)

```text
~/.harness/
├── .gitattributes           # "* text=auto eol=lf" — защита bash-скриптов скиллов от CRLF в WSL/Windows
├── .gitignore               # Игнорирует local.yaml, local.env, state/
├── harness.yaml             # Синхронизируемые настройки и абстрактные профили моделей (Model Tiers)
├── local.yaml               # (gitignored) Локальные переопределения путей/профилей конкретной машины
├── local.env                # (gitignored) Секреты и переменные окружения для скиллов (SSH хосты, токены)
├── personas/                # Личности (Markdown + YAML frontmatter)
├── skills/                  # Каноническая библиотека скиллов (SKILL.md + scripts/ + references/)
│   └── harness-meta/        # Встроенный мета-скилл создания личностей, скиллов и команд
├── teams/                   # Топологии и составы команд (YAML)
└── state/                   # (gitignored) Локальное состояние машины
    ├── auth.token           # Токен доступа к локальному демону (0600)
    ├── chats/               # Постоянные одиночные чаты (метаданные + events.jsonl)
    └── runs/
        └── <run_id>/
            ├── run.json         # Конфиг, статус, ProviderSessionIDs, метрики
            ├── events.jsonl     # Строго упорядоченный журнал событий (seq: 1..N)
            ├── artifacts/       # Доска артефактов (управляется через MCP с ревизиями)
            ├── worktrees/       # Опциональные управляемые демоном git worktrees
            └── agents/
                └── <agent_id>/
                    └── skills/  # Read-only (0555/0444) копии разрешённых этому агенту скиллов
```

По умолчанию для задач «без проекта» (дизайн, личные заметки, аналитика, документы) рабочие файлы создаются в удобной видимой папке **`~/HarnessWorkspaces/<YYYY-MM-DD>-<slug>/`** (настраивается в `harness.yaml`), чтобы результаты всегда были под рукой в Finder / Explorer / терминале.

---

## 4. Модель данных: Профили моделей, Личности, Скиллы, Команды

### 4.1. Профили моделей (`harness.yaml` + `local.yaml`) — отвязка команд от конкретного провайдера

Чтобы при покупке подписки OpenAI (`codex`) или временном исчерпании 5-часовой квоты `agy` не переписывать вручную десятки файлов `teams/*.yaml`, команды ссылаются на **логические профили (Tiers)**, маппинг которых задаётся в `harness.yaml` (и может переключаться пресетами в 1 клик):

```yaml
# ~/.harness/harness.yaml
default_profile_set: agy-only   # Можно переключить на "hybrid-agy-codex" или "economy"
default_scratch_dir: "~/HarnessWorkspaces"

profile_sets:
  agy-only:
    frontier:  { backend: agy, model: "Gemini 4 Carbon",   effort: high }
    reasoning: { backend: agy, model: "Gemini 4 Neon",     effort: high }
    coder:     { backend: agy, model: "Gemini 4 Neon",     effort: medium }
    fast:      { backend: agy, model: "Gemini 4 Hydrogen", effort: low }

  hybrid-agy-codex:
    frontier:  { backend: agy,   model: "Gemini 4 Carbon",   effort: high }
    reasoning: { backend: agy,   model: "Gemini 4 Neon",     effort: high }
    coder:     { backend: codex, model: "gpt-5.4",           effort: medium }
    fast:      { backend: agy,   model: "Gemini 4 Hydrogen", effort: low }
```

При этом любой участник команды всё равно может явно переопределить `backend` и `model`, если нужно сравнить конкретную модель.

### 4.2. Личность (`personas/<id>.md`)

```markdown
---
id: system-architect
name: Системный архитектор
description: Отвечает за модульную декомпозицию, контракты, производительность и техническую целостность системы.
default_tier: frontier
workspace_access: readonly          # Подсказка планировщику: параллелится с другими читателями общего Cwd
preferred_workspace_mode: shared    # shared | worktree
suggested_skills: []
---

# Роль и принципы
Ты — системный архитектор проекта. Ты понимаешь систему на уровне модулей, границ ответственности, потоков данных и стоимости поддержки.
...
```

### 4.3. Скилл (`skills/<id>/SKILL.md`)

Стандартная структура `skills/<id>/SKILL.md` (+ `scripts/`, `references/`).
* Переменные из `~/.harness/local.env` (если их имена явно перечислены в `required_env: [...]` во frontmatter скилла) прокидываются в окружение агента, которому назначен этот скилл. Таким образом сами скиллы синхронизируются через Git между WSL и Mac без утечки IP-адресов и ключей.
* Команда `harness validate` проверяет скиллы и конфиги на отсутствие CRLF, секретов и захардкоженных непереносимых путей (`/home/...`, `/Users/...`).

### 4.4. Команда (`teams/<id>.yaml`)

```yaml
id: overnight-autoresearch
name: Ночной поиск оптимизаций производительности
description: Ставит гипотезы ускорения, проверяет бенчмарками в изолированных ветках и проходит фильтр качества кода.

entry: lead_researcher

topology:
  mode: directed
  edges:
    - lead_researcher <-> experimenter
    - experimenter <-> quality_reviewer
    - lead_researcher <-> quality_reviewer

defaults:
  autonomy: workspace-auto
  unattended: true                # Ночной режим без участия человека (авто-deny зависших интерактивных промптов)
  stop_condition: timer           # on_complete | timer
  budgets:
    max_wall_time: 6h
    max_total_turns: 100
    max_tool_calls: 1200          # Защита от чрезмерно длинных внутренних циклов внутри одного хода
    min_quota_remaining_pct: 10   # Авто-пауза, если `agy usage --json` показывает < 10% остатка окна подписки
    wrapup_reserve_time: 10m      # Защищённый резерв времени ТОЛЬКО на финальный отчёт lead_researcher
    wrapup_reserve_turns: 3       # Защищённый резерв ходов ТОЛЬКО на финальный отчёт
    max_concurrency: 2
    max_active_processes: 2       # Лимит одновременно живых CLI Language Server в RAM
    max_unproductive_pairs: 4     # Макс. обменов в паре без нового артефакта/коммита

members:
  - id: lead_researcher
    persona: perf-lead
    tier: reasoning
    session_scope: reset_every_n_turns
    reset_turns: 12               # Сброс контекста каждые 12 ходов с опорой на lab-notebook.md
    workspace_access: readonly
    can_complete: true
    skills: []

  - id: experimenter
    persona: perf-coder
    tier: coder
    session_scope: per_cycle      # Чистый контекст на каждую гипотезу -> нет O(N^2) выгорания токенов!
    workspace_mode: worktree      # Демон выдаёт изолированный git worktree на цикл
    workspace_access: readwrite
    skills: [run-benchmarks]

  - id: quality_reviewer
    persona: critic-code-quality
    tier: frontier
    session_scope: per_cycle
    workspace_access: readonly
    skills: []
```

---

## 5. Контракт адаптеров CLI (`BackendAdapter`) и переносимость контекста

### 5.1. Интерфейс `BackendAdapter` (с поддержкой `Resume`, гибернации и опроса квот)

```go
type BackendAdapter interface {
    Name() string // "agy", "codex", "claude", "mock"
    Doctor(ctx context.Context) (BackendHealth, error)
    ListModels(ctx context.Context) ([]ModelInfo, error)
    // Опциональный опрос остатка квоты подписки (например, через `agy usage --json`)
    QueryQuota(ctx context.Context) (*QuotaSnapshot, error)
    StartSession(ctx context.Context, cfg SessionConfig) (AgentSession, error)
}

type SessionConfig struct {
    RunID                   string
    AgentID                 string
    Cwd                     string
    ReadOnlySkillDirs       []string          // Только staged-копии скиллов этого агента (0555/0444)
    ExtraWriteDirs          []string          // Пусто по умолчанию; задаётся только если роли явно нужен доп. dir
    Env                     map[string]string // Включая required_env из local.env
    Model                   string
    Effort                  string
    Autonomy                AutonomyMode
    IsolateGlobalMCP        bool              // По умолчанию true для команд (не тянуть лишние глобальные MCP)
    ResumeProviderSessionID string            // Если задан — возобновляет нативную сессию того же CLI
    BootstrapBrief          string            // Используется при новой сессии или Portable Context Hydration
    CoordinationMCP         *MCPClientConfig  // nil для чистого 1-на-1 чата без командных тулов
}

type TurnResult struct {
    ProviderSessionID string // Сохраняется в run.json после каждого хода для гибернации и crash recovery
    StopReason        string
    ToolCallsCount    int
    DurationMs        int64
    Usage             *TokenUsage // Если бэкенд вернул метрики токенов
}
```

### 5.2. Portable Context Hydration (кросс-провайдерное переключение и защита от потери сессии)

Нативные сессии `agy` и `codex` несовместимы между собой. Чтобы пользователь мог:
* прямо посреди одиночного чата переключить собеседника с `agy (Gemini 4 Carbon)` на `codex (GPT-5.4)`;
* при исчерпании квоты одного провайдера (`paused_quota`) переключить роль в команде на другой провайдер и нажать `Resume`;
* безболезненно сбрасывать раздутый контекст (`reset_every_n_turns`),

в ядро встроен **`ContextHydrator`**:
1. Если `backend` не менялся и `ResumeProviderSessionID` валиден (и не сработал `session_scope` reset) — используется **нативный `resume` CLI** (0 лишних токенов на пересказ).
2. Если `backend` сменился (или сработал плановый сброс контекста) — `ContextHydrator` собирает компактный детерминированный пакет из `events.jsonl` и доски артефактов:
   * актуальный `SystemEnvelope` роли;
   * индекс всех артефактов на доске (`artifacts/*.md` с их `summary`);
   * скользящее окно последних $K$ сообщений этого агента (и краткую выжимку предыдущих из чекпоинта) + текущее входящее сообщение.

Кроме того, чтобы авто-компактизация внутри CLI никогда не вызывала «амнезию личности», планировщик предваряет каждое доставляемое агенту сообщение коротким 3-строчным заголовком-напоминанием (`[Role: <id> | Allowed peers: ... | Turn budget left: ...]`).

### 5.3. Детали интеграции по CLI и обязательный Spike Этапа 0 (`agy`)

| Провайдер | Транспорт и сессии | Подключение координационного MCP | Контроль квот и изоляция |
| :--- | :--- | :--- | :--- |
| **`agy` (MVP)** | Проверка на Этапе 0: `agy acp` vs `agy -p --no-server --input-format stream-json --output-format stream-json --conversation <id> --model <m> --effort <e> --mode <mode>` | Streamable HTTP (`http://127.0.0.1:<port>/mcp`) или stdio `harness mcp-stdio` через ACP `session/new` (`mcpServers`) / изолированный `--gemini-dir` профиля воркера | Опрос квоты через `agy usage --json`; изолированный конфиг воркера отключает лишние глобальные MCP пользователя, экономя тысячи токенов на схемах тулов |
| **`codex` (Этап 4)** | `codex-acp` / `codex app-server` (JSON-RPC) или `codex exec [resume <id>] --json -m <m>` | `-c mcp_servers.harness.command=...` или ACP `mcpServers` с `HARNESS_AGENT_TOKEN` в `env` | Песочница `--full-auto` для `workspace-auto`; единый процессный супервизор |
| **`claude` (Будущее)** | `claude -p --input-format stream-json --output-format stream-json [--resume <id>]` | `--mcp-config <ephemeral_mcp.json>` + `--strict-mcp-config` (отсекает лишние глобальные MCP!) | `--append-system-prompt`, маппинг режимов прав |

> **Что именно проверяет 15-минутный Spike Этапа 0 на текущей машине:**
> 1. Передачу `--model` и `--effort` в `agy acp` (через JSON-RPC методы сессии/конфига) в сравнении с `agy -p --no-server --input-format stream-json`.
> 2. Изоляцию MCP-сервера команды без модификации пользовательского `~/.gemini/config/mcp_config.json` (при сохранении авторизации Google One!).
> 3. Формат JSON-ответа `agy usage --json` для парсера квот.

---

## 6. Протокол координации команды, планировщик и надёжность

### 6.1. Инструменты MCP `harness` (с защитой от коллизий имён и перезаписи артефактов)

Чтобы модель никогда не путала инструменты команды Harness со встроенными инструментами самого `agy` (`send_message`, `invoke_subagent`, системные `<artifacts>`), все инструменты MCP имеют явные доменные имена:

1. `team_list_members()` — состав команды, разрешённые по графу связи, статусы участников и список артефактов на доске с их текущими `revision`.
2. `team_send(to, summary, artifact_refs?)` — отправка сообщения соседу по графу `topology` (лимит `4000` символов).
3. `board_write_artifact(name, summary, content, mode="overwrite"|"append", expected_revision?)` — атомарная запись артефакта через демон с оптимистичной блокировкой (`expected_revision`). Исключает ситуацию, когда два параллельных агента затирают `lab-notebook.md` друг друга (Lost Update). Агенты **не пишут** в папку `artifacts/` в обход этого инструмента.
4. `board_read_artifact(name)` — чтение артефакта и его текущего `revision`.
5. `team_create_worktree(name, base_ref?)` *(опционален: доступен только в git-проектах, если не запрещён политикой)* — просит демон создать чистый `git worktree` в `state/runs/<id>/worktrees/<name>` и возвращает путь к нему. Позволяет агенту-экспериментатору динамически проверять гипотезы в песочнице без `--dangerously-skip-permissions`.
6. `team_ask_user(question)` — запрос к человеку (в режиме `unattended: true` мгновенно возвращает `"unattended_mode: make best autonomous decision and document assumption"`).
7. `team_complete_run(status, summary, recommended_artifacts?)` *(только у ролей с `can_complete: true`)* — завершение работы команды и публикация итогового отчёта.
8. `meta_upsert_entity(kind, id, content)` / `meta_validate()` *(подключаются **только** при активном скилле `harness-meta`)* — безопасное создание/обновление `personas`, `skills` и `teams` с обязательной валидацией схемы демоном без выдачи прямого write-доступа ко всему `~/.harness/`.

### 6.2. Алгоритмы планировщика: отсутствие потерь, защита от пинг-понга и резерв на финал

1. **Проверка результата каждого хода (`on_turn_end` вместо глобального ожидания тишины):**
   * Как только воркер (не `entry`-лид в интерактивном ожидании) завершает ход, вызванный входящим сообщением от агента `X`, и за этот ход **не вызвал** ни `team_send`, ни `team_complete_run`, ни `team_ask_user`, планировщик **не пересылает сырой черновой stdout наугад**, а сразу уведомляет отправителя `X` компактным системным событием (прикладывая список обновлённых за ход артефактов и краткий хвост финального ответа воркера). Ни один ответ в параллельных ветках (`lead -> reviewer_1` + `lead -> reviewer_2`) никогда не теряется.
2. **Честный детектор бесплодного спора (`max_unproductive_pairs`):**
   * Счётчик обменов между парой `(A, B)` **не сбрасывается** от вызовов `read_file` или `git diff` — он сбрасывается только при реальном прогрессе (новая ревизия на доске артефактов, новый git-коммит в worktree, сообщение от пользователя или вмешательство `entry`-лида). При превышении порога пара замораживается, а `entry`-лид получает эскалацию для принятия волевого решения.
3. **Защищённый резерв завершения (`wrapup_reserve`):**
   * `wrapup_reserve_turns` (например, `3`) и `wrapup_reserve_time` (например, `10m`) вычитаются из рабочего пула второстепенных воркеров заранее.
   * Как только рабочий пул исчерпан (или остаток квоты по `agy usage --json` упал до `min_quota_remaining_pct`), планировщик делает `CancelTurn` всем активным второстепенным воркерам и отдаёт гарантированный защищённый резерв **только `entry`-агенту** со специальным системным сигналом: *«Рабочий бюджет завершён. Собери результаты из артефактов и вызови `team_complete_run` с итоговым отчётом»*. Утренний отчёт гарантированно дописывается до конца.

### 6.3. Crash Recovery, управление процессами и особенности питания WSL2 / macOS

* **Event-Sourced Recovery:** каждое сообщение (`message_queued`, `message_delivered`), старт/конец хода и `ProviderSessionID` синхронно дописываются (`fsync`) в `events.jsonl` с монотонным номером `seq`. При рестарте демона после ребута ноутбука или падения питания `reconcileInterruptedRuns()` восстанавливает непрочитанные очереди из разницы `queued - delivered` и переводит прерванные прогоны в `paused_interrupted` с кнопкой `Resume` в UI.
* **Чистое завершение дерева процессов (`Process Group Supervision`):** каждый CLI-воркер стартует в собственной группе процессов (`Setpgid: true`) + получает открытый контрольный pipe от демона (при внезапной смерти демона `EOF` на pipe гасит `mcp-stdio`/обёртку даже на macOS, где нет `PR_SET_PDEATHSIG`). При отмене или гибернации демон посылает `SIGTERM` всей группе `-pgid`, ждёт `3s` и добивает `SIGKILL` — никаких сиротских Language Server и тестовых серверов.
* **Ночные прогоны на macOS и WSL2:**
  * **macOS:** пока есть хотя бы один активный `Run`, демон автоматически держит дочерний системный процесс `/usr/bin/caffeinate -i -w <daemon_pid>`, предотвращая Idle Sleep / App Nap при погасшем экране.
  * **WSL2:** в Windows 11 служба WSL по умолчанию гасит VM через 60 секунд после закрытия последнего окна терминала (`vmIdleTimeout`). Команда `harness doctor` на WSL2 детектирует эту настройку, предупреждает перед запуском длинного `unattended` прогона и даёт готовую строку для `%USERPROFILE%\.wslconfig` (`vmIdleTimeout=-1`) либо команду запуска в живой `tmux`/терминальной сессии.

---

## 7. Одиночный чат, Мета-платформа и Бенчмаркинг команд

### 7.1. Полноценный одиночный чат (Single Chat)
* Хранится в `~/.harness/state/chats/<chat_id>/` с автозаголовком, поиском, закреплением и историей.
* Не подключает командные MCP-инструменты `team_*` по умолчанию (ноль лишних токенов в системном промпте!), но позволяет в 1 клик включить:
  * любую **Persona** и набор **Skills** (включая `harness-meta`);
  * смену модели и провайдера между сообщениями (через нативный `resume` или `ContextHydrator`);
  * кнопку **«Передать команде (Promote to Team)»** — выбираешь команду, и текущий диалог (или его резюме) автоматически становится стартовым артефактом `context.md` и целью `goal` нового командного `Run`.

### 7.2. Саморазвитие и сравнение эффективности команд (`harness bench`)
* Подключив скилл `harness-meta` в чате (или запустив мета-команду), можно попросить агента создать новые скиллы, расписать роли под специфический домен (инфраструктура, UI/UX-критика, аналитика данных) или сгенерировать 3 варианта команды под задачу — все сущности создаются через валидирующий `meta_upsert_entity`.
* Команда `harness bench --task task.md --teams team-a,team-b [--workdir /path/to/repo]` автоматически клонирует/создаёт отдельные временные рабочие копии под каждую конфигурацию команды, прогоняет их и выдаёт сводную таблицу:
  * `wall_time`, `total_turns`, `total_tool_calls`, дельта расхода квоты (`agy usage`), статус завершения и пути к итоговым артефактам (плюс опциональный вердикт агента-судьи `--judge critic-persona`).

---

## 8. Интерфейсы (CLI и защищённый локальный Web UI)

### 8.1. CLI (`harness`)
* `harness up` / `harness ui` — запуск демона и открытие Web UI (`http://127.0.0.1:4700`).
* `harness doctor` — диагностика `agy` (и статуса `agy usage`), `codex`, `git`, `.gitattributes`, `caffeinate` (macOS) и `vmIdleTimeout` (WSL2).
* `harness chat [-p persona] [-t tier | -m model] [-b backend] [-s skill1,skill2] [-C dir]` — быстрый интерактивный чат в терминале.
* `harness run --team <id> --goal "..." [--duration 4h] [--unattended] [--profile-set hybrid] [-C dir]` — запуск команды из терминала / скрипта.
* `harness bench ...` — сравнение конфигураций команд на одной задаче.
* `harness validate` — валидация всех `personas`, `skills`, `teams` и проверка переносимости WSL ↔ Mac.

### 8.2. Web UI (Сфокусированный MVP + строгая безопасность `localhost`)
В MVP входят два продуманных рабочих экрана + боковая панель запусков:
1. **Chat:** список тредов, селектор профиля/модели/бэкенда, подключение Persona и Skills, папка проекта (или `~/HarnessWorkspaces/...`), стриминг мыслей и тулов, кнопка **Promote to Team**.
2. **Team Room:**
   * шапка с целью, прогрессом времени/ходов/вызовов тулов, индикатором остатка квоты подписки и кнопками `Pause`, `Resume`, `Wrap Up Now` (немедленно переводит команду в фазу финального отчёта!), `Stop`;
   * схема участников команды с живыми статусами (`idle/hibernated`, `thinking`, `tool: ...`, `waiting approval`);
   * центральная лента межролевых сообщений и переключение во внутренний лог любого участника + поле ввода (`@lead` или `@любой_агент`, с галочкой `Interrupt`);
   * правая панель **Доски артефактов** с версиями (`rev 1..N`) и кнопкой сохранения/экспорта любого артефакта.

**Надёжность стриминга и безопасность браузерного клиента:**
* SSE-поток `/api/events` передаёт `id: <seq>` из `events.jsonl` и поддерживает стандартный заголовок `Last-Event-ID` — перезагрузка вкладки или пробуждение ноутбука догружает пропущенные события без дублей и разрывов.
* **Защита от локальных атак (XSS / CSRF / Cross-Port Cookie Leakage):**
  * На `127.0.0.1` cookies не изолируются браузером по портам (любой запущенный рядом `localhost:3000` dev-сервер тестируемого проекта считается same-site). Поэтому демон проверяет строгий `Origin: http://127.0.0.1:4700` / `Sec-Fetch-Site: same-origin` + кастомный заголовок `X-Harness-CSRF` (или session token в `sessionStorage` + одноразовый SSE-тикет) **на всех эндпоинтах, включая `GET` и `SSE`**.
  * Строгий `Content-Security-Policy` (`default-src 'self'; script-src 'self'; object-src 'none'`) и рендеринг Markdown агентов **без исполнения сырого HTML** исключают Stored XSS → RCE через вывод моделей.
  * В WSL2 открытие браузера экранирует URL без передачи сырых `&` через `cmd.exe`.

---

## 9. План реализации (бережный к токенам и ориентированный на быструю проверку на WSL и Mac)

1. **Этап 0 — Протокольный Spike `agy` (15 мин, < 1% дневной квоты на модели `Hydrogen`):**
   * Проверяем живой цикл `agy acp` vs `agy -p --no-server --input-format stream-json`, передачу модели/effort, подключение локального HTTP/stdio MCP без записи в глобальный `~/.gemini/config/mcp_config.json` и формат `agy usage --json`.
2. **Этап 1 — Фундамент, CLI, `mock` + `agy` адаптеры и Single Chat:**
   * Каркас Go-проекта, инициализация `~/.harness/` (с `.gitattributes`, `harness.yaml`, `harness validate`, `harness doctor`).
   * Детерминированный `mock`-адаптер (позволяет гонять автотесты планировщика и UI за **0 токенов** подписки) + боевой `agy`-адаптер + `ContextHydrator`.
   * Консольный `harness chat` и экран **Chat** в Web UI.
3. **Этап 2 — Командный рантайм, MCP-координация, гибернация и Team Room:**
   * Loopback `/mcp` + `harness mcp-stdio` с `HARNESS_AGENT_TOKEN`, доска артефактов с ревизиями, `RWLock` по `Cwd`, опциональные демонические `git worktree`, `wrapup_reserve`, `session_scope` (`per_cycle` / `reset_every_n_turns`), crash recovery из `events.jsonl`, `caffeinate` на macOS.
   * Экран **Team Room** в Web UI + функция **Promote Chat to Team**.
4. **Этап 3 — Стартовый пакет личностей/скиллов, `harness-meta`, `harness bench` и кросс-сборка WSL + Mac:**
   * Готовые шаблоны из коробки: продуктовая команда (`lead` + `architect` + `coder` + `reviewers`), ночной `overnight-autoresearch`, мета-скилл `harness-meta` и команда `harness bench`.
   * Сборка статических бинарников под текущую WSL2-машину (`linux/amd64`) и твой Mac (`darwin/arm64` / `darwin/amd64`), полевые испытания на реальных задачах.
5. **Этап 4 (по мере подключения подписки OpenAI) — Адаптер `codex`:**
   * Подключение `CodexAdapter` и профиля `hybrid-agy-codex` без единого изменения в ядре, UI или существующих личностях и скиллах.

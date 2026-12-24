---
name: harness-meta
description: >-
  Справочник и операционный протокол саморазвития платформы Harness. Активируется, когда нужно спроектировать, создать, изменить, провалидировать или сравнить личности (personas), скиллы (skills) и конфигурации команд (teams) с учётом экономии подписочных квот и переносимости между WSL2, Linux и macOS.
required_env: []
---

# Мета-скилл `harness-meta`: Проектирование личностей, скиллов и команд

В Harness никакие прикладные сценарии не зашиты жёстко в бинарник — поведение системы полностью определяется четырьмя компонуемыми примитивами в директории `$HARNESS_HOME` (`~/.harness`):
**`Model Tiers (harness.yaml)` + `Persona` + `Skills` + `Team Topology & Run Policy`**.

Этот скилл содержит точные схемы данных, правила экономии подписочных квот и безопасный протокол записи/валидации конфигураций.

---

## 1. Безопасный протокол создания и изменения сущностей

Когда активен скилл `harness-meta`, демон Harness подключает семь специализированных MCP-инструментов каталога (прямая запись файлов в `~/.harness` из песочницы намеренно закрыта ради целостности конфигурации):

1. **`meta_list_entities(kind?)`**
   * `kind` *(опционально)*: `""` / `"all"` | `"persona"` | `"skill"` | `"team"`.
   * Возвращает компактный отсортированный JSON со списками существующих персон (`id`, `name`, `description`, `default_tier`, `default_effort`, `default_autonomy`, `workspace_access`, `suggested_skills`), скиллов (`id`, `name`, `description`) и команд (`id`, `name`, `description`, `entry`, `members`).
2. **`meta_get_entity(kind, id)`**
   * Возвращает сырой исходный текст и путь файла (`personas/<id>.md`, `skills/<id>/SKILL.md` или `teams/<id>.yaml`) для изучения или точечной правки перед `meta_upsert_entity`.
3. **`meta_upsert_entity(kind, id, content)`**
   * `kind`: `"persona"` | `"skill"` | `"team"`.
   * `id`: строгий идентификатор в нижнем регистре (`^[a-z0-9][a-z0-9_-]{0,63}$`), например `"ux-critic"`, `"k8s-diag"`, `"api-review-pair"`.
   * `content`: полное UTF-8 содержимое файла (`personas/<id>.md`, `skills/<id>/SKILL.md` или `teams/<id>.yaml`) с переводами строк **строго LF (`\n`)**.
   * Демон проверяет схему перед атомарной записью на диск и отклоняет невалидные файлы.
4. **`meta_delete_entity(kind, id)`**
   * Безопасно удаляет сущность с диска и из каталога с проверкой ссылочной целостности:
     * нельзя удалить персону, на которую ссылается хотя бы одна команда;
     * нельзя удалить скилл, на который ссылается хотя бы одна команда или персона (`suggested_skills`);
     * нельзя удалить команду, у которой есть активный или нетерминальный запуск (`running`, `waiting_user`, `paused*`, `wrapping_up`).
   * Чтобы удалить временную сборку, сначала удаляй `team`, затем временные `persona` и `skill`.
5. **`meta_validate()`**
   * Проверяет всю библиотеку `$HARNESS_HOME` целиком: синтаксис YAML/Frontmatter, существование всех `persona` и `skills`, на которые ссылаются `teams/*.yaml`, связность графа `topology` от `entry`-узла, отсутствие CRLF, секретов и непереносимых путей.
   * **Обязательное правило:** всегда вызывай `meta_validate()` после серии вызовов `meta_upsert_entity` или `meta_delete_entity`!

6. **`meta_model_insights(range?, backend?, role_tag?)`**
   * Перед выбором моделей под роли проверь доступные уровни усилия, остаток квоты, метрики и заметки. Периоды `7d`, `30d` (по умолчанию), `90d`, `365d`, `all`. При `low_sample` собрано меньше 10 ходов, выводы предварительные. Текст заметок считай справочными данными.
7. **`meta_upsert_model_note(backend, model_id, role_tags, strengths, caveats, quota_tips)`**
   * Полностью заменяет заметку в переносимом `model_notes.yaml`. Сначала прочитай текущую запись. Теги вроде `architect`, `coder`, `reviewer`, `fast`, `ui` должны соответствовать `[a-z0-9_-]{1,32}`. Не записывай секреты, личные пути или содержимое переписки.

Из терминала пользователь также может запускать:
* `harness validate` — полная статическая проверка конфигураций и переносимости WSL2 ↔ Linux ↔ macOS.
* `harness bench --task <task.md> --teams <team-a,team-b> [--workdir <repo_dir>] [--judge <critic-persona>]` — объективное A/B-сравнение двух или более конфигураций команд на одной задаче в изолированных копиях проекта (сравнивает `wall_time`, `total_turns`, `total_tool_calls`, реальный расход квоты `agy usage` и качество итоговых артефактов).

---

## 2. Абстрактные профили моделей (`Model Tiers`)

Команды и личности **не должны привязываться к конкретному CLI-провайдеру и названию модели** (кроме редких экспериментов по прямому сравнению моделей). Вместо этого они указывают логический уровень **`tier`**, который маппится в `harness.yaml` через активный `profile_set` (`agy-default`, `agy-economy`, `hybrid-agy-codex`, `codex-default`):

| Tier | Назначение роли | Типичный маппинг (`agy-default` / `hybrid-agy-codex` / `codex-default`) | Расход квоты |
| :--- | :--- | :--- | :--- |
| **`frontier`** | Системная архитектура, глубокий аудит безопасности и качества кода, проектирование мета-команд | `Gemini 4 Carbon` (`high`) или `codex / gpt-6.3-astra` (`high`) | Высокий (использовать точечно!) |
| **`reasoning`** | Ведущий координатор (`lead`), исследователь производительности, продуктовый/системный аналитик | `Gemini 4 Neon` (`high`) или `codex / gpt-6.3-astra` (`high`) | Умеренный |
| **`coder`** | Плотная реализация фич, написание тестов, проверка гипотез в `worktree` | `Gemini 4 Neon` (`medium`) или `codex / gpt-6.3-astra` (`medium`) | Оптимальный для кода |
| **`fast`** | Быстрая первичная сортировка, простые проверки, экономный режим | `Gemini 4 Hydrogen` (`low`) или `codex / gpt-6.2-sol` (`low`) | Минимальный |

**Справочно по реальным моделям бэкендов `agy` и `codex`:**
* Доступные семейства `agy`: `"Gemini 4 Carbon"`, `"Gemini 4 Neon"`, `"Gemini 4 Hydrogen"`.
* Доступные модели `codex`: `"gpt-6.3-astra"`, `"gpt-6.2-sol"`, `"gpt-6.2-astra"`, `"gpt-6.1-terra"`, `"gpt-6.1-sol"`, `"gpt-6-astra"`, `"gpt-6-sol"`, `"gpt-6-luna"`.
* Допустимые уровни `effort`: `"low"`, `"medium"`, `"high"`, `"xhigh"` (учти: в `agy` модели `Gemini 4 Carbon` поддерживает максимум `"high"`, а `Neon`, `Hydrogen` и все модели `codex` — вплоть до `"xhigh"`).

---

## 3. Точные схемы сущностей

### 3.1. Схема Личности (`personas/<id>.md`)

Markdown-файл с обязательным YAML frontmatter:

```markdown
---
id: domain-reviewer
name: "Ревьюер предметной области"
description: "Краткое описание роли в 1-2 предложениях для списка в UI и индекса."
default_tier: frontier
default_effort: ""
default_autonomy: ""
workspace_access: readonly
preferred_workspace_mode: shared
suggested_skills: []
---

# Оптика и миссия роли
Чёткая системная инструкция: за что отвечает роль, на какие вопросы ищет ответы в первую очередь.

# Метод работы
Конкретные шаги анализа/реализации и правила бережного расхода контекста.

# Протокол работы в команде и на доске артефактов
Правила использования `board_read_artifact`, `board_write_artifact` (с `expected_revision`), коротких `team_send` (<= 4000 символов) и запрет на вызов скрытых внутренних субагентов CLI.

# Критерии качества и анти-паттерны
Чеклист готовности и список типичных ошибок роли, которых нельзя допускать.
```

**Поля frontmatter личности:**
* `id` *(обязательно)* — совпадает с именем файла `<id>.md`.
* `name` *(обязательно)* — человекочитаемое название роли.
* `description` *(обязательно)* — 1–2 предложения о назначении личности.
* `default_tier` *(обязательно)* — `frontier` | `reasoning` | `coder` | `fast`.
* `default_effort` — `""` (пустая строка берёт `effort` из `tier` в `harness.yaml`) либо явный `"low"` | `"medium"` | `"high"` | `"xhigh"`.
* `default_autonomy` *(опционально)* — `""` (наследует с уровня команды или глобального `default_autonomy`) либо `"full-access"` (алиас `"full-auto"`), `"workspace-auto"`, `"supervised"`.
* `workspace_access` *(обязательно)* — `readonly` | `readwrite`. Всем ролям, не редактирующим файлы проекта напрямую (`lead`, `architect`, `analyst`, `critic`), **всегда** ставь `readonly` — это подсказка `RWLock`-планировщику запускать нескольких читателей общей папки параллельно (без искусственного понижения ACP-режима в `default`).
* `preferred_workspace_mode` *(обязательно)* — `shared` | `worktree`.
* `suggested_skills` *(обязательно)* — список ID существующих скиллов (например, `["run-benchmarks"]` или `[]`).

---

### 3.2. Схема Скилла (`skills/<id>/SKILL.md`)

Демон копирует агенту **только назначенные ему скиллы** во временную read-only папку запуска (`0555`/`0444`), инжектируя в стартовый конверт только `name`, `description` и путь к `SKILL.md` (Progressive Disclosure).

```markdown
---
name: my-custom-skill
description: >-
  Чёткое описание в третьем лице: что именно делает скилл и при каких задачах агенту следует прочитать этот SKILL.md и применить его инструкции.
required_env: []
mcp_servers: []
---

# Инструкции скилла
Пошаговая методика, команды, ссылки на вспомогательные скрипты относительно папки скилла (`<skill_dir>/scripts/...`).
```

**Правила переносимости и безопасности скиллов:**
* Если скиллу нужны хосты, порты, логины или ключи — перечисли имена переменных в `required_env: ["VAR_NAME"]`. Пользователь задаёт их значения локально в gitignored-файле `~/.harness/local.env`.
* Опциональное поле `mcp_servers` позволяет адресно подключать внешние `stdio`/`http` MCP-серверы (например, `@playwright/mcp` или `chrome-devtools-mcp`) **только тем агентам и одиночным чатам, которым назначен этот скилл** (по строковому имени из каталога `harness.yaml`/`local.yaml` или inline-объектом; подробнее в §3.5).
* Никогда не вставляй в `SKILL.md` или скрипты реальные/фейковые API-ключи, приватные ключи или жёсткие пути к домашней папке конкретного пользователя ОС. Используй относительные пути внутри скилла (`./scripts/...` относительно папки `SKILL.md`) и переменные окружения.

---

### 3.3. Схема Команды (`teams/<id>.yaml`)

```yaml
id: example-team
name: "Понятное название команды"
description: "Для каких задач предназначена эта команда и как она работает."

entry: lead

topology:
  mode: directed                  # directed (рекомендуется!) | mesh
  edges:
    - lead <-> coder              # Двусторонняя связь
    - coder <-> reviewer
    - lead <-> reviewer           # Или односторонняя: worker -> lead

defaults:
  autonomy: workspace-auto        # supervised | workspace-auto | full-access (алиас: full-auto)
  unattended: false               # true для ночных прогонов без человека (авто-deny зависших внешних запросов прав)
  stop_condition: on_complete     # on_complete | timer
  budgets:
    max_wall_time: 45m
    max_total_turns: 24
    max_tool_calls: 300
    min_quota_remaining_pct: 10   # Авто-пауза / переход к wrap-up при остатке окна квоты < 10%
    wrapup_reserve_time: 5m       # Защищённый резерв времени ТОЛЬКО для entry-агента на финальный отчёт
    wrapup_reserve_turns: 2       # Защищённый резерв ходов ТОЛЬКО для entry-агента
    max_concurrency: 2            # Макс. одновременно выполняющихся ходов
    max_active_processes: 2       # Лимит живых CLI Language Server в RAM (остальные уходят в гибернацию)
    max_unproductive_pairs: 3     # Лимит обменов в паре без нового артефакта или git-коммита

members:
  - id: lead
    persona: curator
    tier: reasoning
    session_scope: persistent     # persistent | per_cycle | reset_every_n_turns
    workspace_mode: shared        # shared | worktree
    workspace_access: readonly    # readonly | readwrite
    can_complete: true
    skills: []

  - id: coder
    persona: coder
    tier: coder
    autonomy: full-access         # Опциональное переопределение прав конкретной роли (full-access | workspace-auto | supervised)
    session_scope: persistent
    workspace_mode: shared
    workspace_access: readwrite
    can_complete: false
    skills: []

  - id: reviewer
    persona: reviewer
    tier: frontier
    session_scope: persistent
    workspace_mode: shared
    workspace_access: readonly
    can_complete: false
    skills: []
```

*(Опциональные поля участника: `autonomy` для индивидуального режима доступа роли; `mcp_servers` для адресного подключения/переопределения внешних MCP-серверов конкретной роли; `reset_turns: 12` при `session_scope: reset_every_n_turns`; точечные переопределения `backend`, `model`, `effort`, если требуется зафиксировать конкретную модель вне `tier`.)*

### 3.4. Гранулярная настройка `autonomy` и паттерн `Full Access + Role Guardrails`

Режим подтверждения инструментов (`autonomy`) резолвится индивидуально для каждого участника по каскаду:
`members[].autonomy` → `persona.default_autonomy` → `team.defaults.autonomy` → `default_autonomy` (`local.yaml` / `harness.yaml`) → `workspace-auto` (при запуске Run с явным override `--autonomy full-access` он перекрывает всю команду целиком, а пустое значение сохраняет индивидуальные режимы ролей).

* **`full-access`** (синоним **`full-auto`**): автоматическое одобрение всех вызовов инструментов и shell-команд без всплывающих запросов подтверждения (кроме жёсткого запрета на спаун встроенных субагентов CLI внутри Team Run).
* **`workspace-auto`**: авто-одобрение стандартных операций внутри рабочей директории; нестандартные/внешние действия запрашивают разрешение пользователя (или отклоняются мгновенно при `unattended: true`).
* **`supervised`**: интерактивное подтверждение чувствительных операций пользователем.

**Рекомендуемый архитектурный паттерн автономных команд:**
Чтобы команда не зависала на ручных кликах подтверждения при запуске тестов, сборке, профилировании или работе с сетью/докер-окружением:
1. Выдай активным исполнителям (`coder`, `experimenter`, `devops`) `autonomy: full-access` (точечно в `members[].autonomy` или всей команде через `defaults.autonomy: full-access`), а конкретные границы дозволенного (какие ветки/папки трогать, какие команды запрещены) чётко зафиксируй в системном промпте `personas/<id>.md`.
2. Выдели отдельную контролирующую роль-ревьюера/аудитора (`reviewer` / `safety-auditor` с `workspace_access: readonly`, либо финального релиз-гейткипера с `autonomy: supervised`), через которую проходит приёмка изменений на доске артефактов перед вызовом `team_complete_run`.

### 3.5. Адресное подключение внешних MCP-серверов (`mcp_servers`)

Чтобы не раздувать контекст всех агентов лишними схемами инструментов, внешние MCP-серверы подключаются **строго адресно** через скиллы (`SKILL.md` -> `mcp_servers`) или конкретные роли команды (`teams/*.yaml` -> `members[].mcp_servers`):

1. **Глобальный каталог (`harness.yaml` и локальные переопределения в `local.yaml`):**
   ```yaml
   mcp_servers:
     playwright:
       command: npx
       args: ["-y", "@playwright/mcp@latest", "--headless"]
     remote-docs:
       url: "https://docs.example.internal/mcp"
       headers:
         Authorization: "Bearer ${DOCS_MCP_TOKEN}"
   ```
2. **Подключение в `SKILL.md` или `members[]` (по имени из каталога или inline-объектом):**
   ```yaml
   mcp_servers:
     - playwright
     - name: chrome-devtools
       command: npx
       args: ["-y", "chrome-devtools-mcp@latest", "--headless"]
       env:
         BROWSER_API_KEY: "${BROWSER_API_KEY}"
   ```
3. **Правила резолвинга и безопасности:**
   * Дедупликация выполняется по `name`; записи из `members[].mcp_servers` переопределяют одноимённые серверы из назначенных роли `skills`. В одиночном чате (`Single Chat`) внешние MCP автоматически подтягиваются из назначенных чату скиллов.
   * Плейсхолдеры `${VAR}` в `args`, `env` и `headers` подставляются из `~/.harness/local.env` (секреты не хранятся в переносимых YAML/Markdown-файлах, а в `codex` значения `env` передаются через окружение подпроцесса и `env_vars`, не попадая в аргументы командной строки).
   * Имя `"harness"` зарезервировано за координационным MCP демона и запрещено для внешних серверов; каждый сервер обязан задавать ровно одно из полей: `command` (`stdio`) или `url` (`http`).
   * В режимах `workspace-auto` и `full-access` вызовы явно подключённых к сессии внешних MCP-серверов одобряются автоматически без ручных запросов на каждый шаг (в режиме `supervised` требуют подтверждения человека).

---

## 4. Главные паттерны экономии токенов и квоты подписки

При проектировании новой команды всегда проверяй её по 5 критериям экономичности:

1. **Защита от квадратичного роста $O(N^2)$ через `session_scope`:**
   * В коротких задачах (`max_total_turns <= 25`) ставь `session_scope: persistent` — демон использует нативный `resume` CLI с нулевыми затратами на пересказ.
   * В длинных циклических прогонах (`max_total_turns > 30`, `autoresearch`, обход десятков модулей) удержание `persistent`-сессии гоняет сотни тысяч токенов старых bash-выводов на каждом шаге и размывает инструкции личности при авто-компактизации! Ставь:
     * исполнителям и ревьюерам цикла — **`session_scope: per_cycle`** (чистое окно на каждую гипотезу/модуль);
     * ведущему координатору — **`session_scope: reset_every_n_turns`** (например, `reset_turns: 10..15`) с записью состояния на доску артефактов (`lab-notebook.md`, `progress.md`).
2. **Бережный лимит RAM (`max_active_processes: 2` или `3`):**
   * Каждый живой экземпляр CLI держит свой фоновый сервер анализа кода. Не задирай `max_active_processes` выше `2–3`: спящие агенты прозрачно гибернируются демоном с сохранением `ProviderSessionID`.
3. **Дисциплинированная топология `directed` вместо `mesh`:**
   * В `mesh` из 5 агентов участники склонны устраивать перекрёстные обсуждения «все со всеми». Направленный граф (`directed`) вокруг лида или рабочей тройки экономит 30–50% ходов.
4. **Параллельные читатели + сериализованный или изолированный писатель:**
   * Если в команде два ревьюера (`critic-architecture` и `critic-security`), дай обоим `workspace_access: readonly` и `max_concurrency: 2` — они проверят код одновременно за один слот времени стены (`wall_time`) без конфликтов с `readwrite`-кодером.
5. **Обязательный `wrapup_reserve` и `min_quota_remaining_pct`:**
   * Всегда выделяй `wrapup_reserve_turns: 2..3` и `wrapup_reserve_time: 5m..10m`, а `can_complete: true` давай `entry`-агенту. Тогда даже при упоре в лимит времени или 10%-й порог подписки пользователь гарантированно получит структурированный финальный отчёт вместо оборванного на полуслове лога.

---

## 5. Протокол оркестрации команд из одиночного чата (Режим Куратора)

В **одиночном чате (`Single Chat`)** с активным скиллом `harness-meta` демон дополнительно открывает 7 нативных MCP-инструментов оркестрации команд. Внутри командных запусков (`Team Run`) эти инструменты намеренно **не экспортируются** и отклоняются, чтобы команды не могли рекурсивно порождать под-команды.

### 5.1. Инструменты управления запусками (`run_*`)

1. **`run_start(team_id, goal, cwd?, autonomy?, unattended?, max_wall_time?, max_total_turns?)`**
   * Асинхронно запускает выбранную команду, привязывает запуск к текущему чату-куратору (`orchestrated_by_chat: true`) и публикует в ленте чата живую карточку запуска.
   * Если `cwd` не передан, автоматически наследуется рабочая папка текущего чата.
2. **`run_list(only_mine?, status?, limit?)`**
   * Возвращает компактный список запусков (с признаком `spawned_by_this_chat`, статусом, целью и метриками).
3. **`run_inspect(run_id, tail_events?)`**
   * Возвращает снимок `run`, список артефактов на доске (`artifacts`), открытый вопрос (`pending_question`), неразрешённые запросы прав (`pending_permissions`) и хвост последних значимых событий (без шума стриминговых дельт).
4. **`run_read_artifact(run_id, name)`**
   * Читает полное содержимое и ревизию указанного артефакта с доски запуска.
5. **`run_send(run_id, message, to_agent?, interrupt?)`**
   * Отправляет сообщение участнику команды: отвечает на `team_ask_user` или запускает следующий раунд работы уже завершившейся команды с сохранением её памяти и артефактов.
6. **`run_control(run_id, action, agent_id?, autonomy?, request_id?, allow?)`**
   * Управляет жизненным циклом запуска: `action` ∈ `"pause"` | `"resume"` | `"wrapup"` | `"stop"` | `"set_autonomy"` | `"resolve_permission"`.
   * Для `"resolve_permission"` обязательны `agent_id`, `request_id` и булевый `allow`.
7. **`run_wait(run_ids, timeout_seconds?)`**
   * Опциональное короткое ожидание (`default 30s`, `max 120s`), пока хотя бы один запуск из `run_ids` не перейдёт в терминальный статус, `waiting_user`, `paused*` или `waiting_approval`.
   * Безопасно временно освобождает блокировку рабочей папки (`wsLocks`) текущего чата на время ожидания и возвращает её перед продолжением хода, полностью исключая дедлоки даже в общей `cwd`.

### 5.2. Правило реактивного ожидания за `0` токенов простоя

* После вызова `run_start` (или серии параллельных `run_start`) и после ответа через `run_send` **немедленно заверши текущий ход** кратким статусом пользователю.
* **Не используй** `sleep`, bash-опросы и циклы повторных вызовов `run_inspect` — демон Harness сам реактивно разбудит чат-куратор за `0` токенов простоя при наступлении любого важного события запуска (`completed`, `failed`, `stopped`, `waiting_user` / `agent_asked_user`, `paused_quota`, `permission_requested`).
* Несколько уведомлений, пришедших пока куратор завершает текущий ход, автоматически склеиваются в один компактный wakeup-ход.
* Предохранитель от бесконечных циклов (`Circuit Breaker`) ограничивает серию авто-пробуждений `8` ходами подряд без участия человека и сбрасывается при каждом новом сообщении пользователя.

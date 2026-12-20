---
name: ui-visual-inspector
description: >-
  Визуальная и геометрическая инспекция любого Web UI в реальном headless Chromium (Playwright через uv): снятие PNG-скриншотов на десктопных и ноутбучных разрешениях, пиксельный DOM-аудит выравнивания тулбаров и переполнений (inspect_ui.py), автономный 0-токен стенд самопроверки интерфейса Harness (harness_demo_harness.py) и интерактивный stdio MCP-сервер браузера (browser_mcp.py).
required_env: []
---

# Скилл `ui-visual-inspector`: Реальный рендер и пиксельный DOM-аудит интерфейсов

Чтение HTML/CSS/JS глазами без реального браузера приводит к «CSS-слепоте»: языковая модель легко пропускает расхождение высоты соседних `<select>` и `<button>` на `3–6px` из-за разного UA `line-height`, вылезание кнопок за правый край карточки на ноутбучном экране `1180x780`, неработающий Markdown-рендер таблиц или ошибку `Content-Security-Policy` в консоли.

Этот скилл объединяет **двойной контур контроля качества UI**:
1. **Визуальный осмотр реальных PNG-скриншотов** (агент обязан открыть каждый сгенерированный `.png` своим инструментом просмотра изображений — `view_image` / `read_file` — и оценить композицию, иерархию, контраст, отступы и читаемость);
2. **Точный математический JS-аудит геометрии DOM (`layout-audit`)** прямо внутри отрендеренной страницы headless Chromium.

Все скрипты расположены в `<skill_dir>/scripts/` (где `<skill_dir>` — директория этого `SKILL.md`) и автоматически подхватывают `playwright` через `uv run --with playwright python3 ...` (с прозрачным фолбэком на системный `python3`, если `playwright` уже установлен в окружении).

---

## 1. Универсальный инспектор любого Web UI (`scripts/inspect_ui.py`)

Используй `inspect_ui.py` для проверки любого локального dev-сервера, фронтенд-приложения или статической страницы сразу на нескольких разрешениях:

```bash
uv run --with playwright python3 <skill_dir>/scripts/inspect_ui.py \
  --url "http://127.0.0.1:3000" \
  --out-dir /tmp/ui-audit \
  --viewports "1440x900,1180x780" \
  --wait-ms 600
```

### Что сохраняет и проверяет `inspect_ui.py`

* Скриншоты каждого разрешения: `<out-dir>/viewport-<WxH>.png` и полноразмерный `<out-dir>/fullpage-<WxH>.png`.
* Машиночитаемый отчёт `<out-dir>/audit-report.json` и сводку `<out-dir>/audit-summary.md`.
* Пять классов дефектов геометрии и рантайма:
  1. **`row_height_mismatch` / `row_alignment_mismatch` («кривые контролы в одном ряду»):** в горизонтальных `flex`/`inline-flex` контейнерах находит соседние интерактивные элементы (`button`, `select`, `input`, однострочный `textarea`, `.btn`, `a.btn`), отличающиеся по высоте на `2..14px` или со смещёнными по вертикали центрами (`>= 2px`). Классическая причина — отсутствие единого `height` / `line-height` у `<select>`, `<button>` и `<a class="btn">`.
  2. **`element_overlap`:** физическое наложение `BoundingClientRect` соседних видимых интерактивных элементов или бейджей более чем на `2px` по обеим осям.
  3. **`horizontal_overflow` / `text_clipping`:** горизонтальный скролл документа, вылезание кнопок за границы карточек/тулбаров, сжатие центральной рабочей колонки менее чем до `340px` на ноутбучном экране, а также обрезка текста в кнопках/бейджах/заголовках без `text-overflow: ellipsis` или уродливый перенос узкой кнопки в `3+` строки.
  4. **`tiny_touch_target`:** видимые кликабельные кнопки, иконки и поля ввода меньше `22x22px`.
  5. **`console_and_network_errors`:** любые необработанные JS-исключения (`pageerror`), ошибки/предупреждения `console.error`/`warn` (включая нарушения `CSP`) и ответы `HTTP 4xx/5xx`.

---

## 2. Автономный 0-токен стенд самопроверки Web UI самого Harness (`scripts/harness_demo_harness.py`)

При разработке или полировке встроенного Web UI платформы **Harness** (`web/static/*`) **категорически запрещено** убивать или перезапускать живой демон пользователя на порту `7470` (`pkill harness` оборвёт твой собственный агентный процесс!).

Вместо этого собери свежий бинарник (`make build`) и запусти изолированный визуальный стенд `harness_demo_harness.py`:

```bash
make build
uv run --with playwright python3 <skill_dir>/scripts/harness_demo_harness.py \
  --harness-bin ./bin/harness \
  --out-dir /tmp/harness-ui-audit
```

### Как работает стенд `harness_demo_harness.py`

1. Создаёт изолированный временный `HARNESS_HOME` в `tempfile.mkdtemp()` и поднимает `./bin/harness --home <tmp_home> up --port 0 --open=false` на случайном свободном loopback-порту, вообще не затрагивая порт `7470`.
2. За **`0` токенов LLM** наполняет `<tmp_home>/state/{chats,runs}` богатыми демонстрационными данными:
   * Активный чат с блоком размышлений (`thought_delta`), вызовами инструментов (`tool_call`), карточкой запроса разрешений (`Allow / Allow & Full Access / Deny`) и Markdown-ответом с кодом и таблицей;
   * Многоролевой прогон `feature-delivery`, где агенты находятся в статусах `thinking`, `tool`, `hibernated`, `waiting_approval`, на доске лежат артефакты `architecture.md` (rev 2) и `review-notes.md` (rev 1), а в ленте есть `team_send`, карточка вопроса к пользователю (`team_ask_user`) и `Final Run Report #1`.
3. Снимает **7 эталонных PNG-экранов** + прогоняет на каждом `layout-audit`:
   * `01-login-guard.png` (`1440x900`) — экран аутентификации Loopback Guard;
   * `02-chat-new-form.png` (`1440x900`) — форма создания одиночного чата;
   * `03-chat-active-stream.png` (`1440x900`) — живой поток чата с мыслями, тулами, карточкой разрешений и Markdown;
   * `04-team-new-form.png` (`1440x900`) — форма запуска Team Run;
   * `05-team-room-cockpit.png` (`1440x900`) — трёхколоночный Team Room со всеми карточками агентов, лентой, артефактом и нижней строкой ввода;
   * `06-library-teams-graph.png` (`1440x900`) — экран Library с SVG-графом топологии команды и редактором валидации;
   * `07-team-room-compact-1180.png` (`1180x780`) — стресс-тест адаптивности трёх колонок и тулбаров на компактном экране ноутбука.
4. Аккуратно останавливает (`SIGTERM`) только свой временный дочерний процесс `harness`, удаляет временный `HARNESS_HOME` и сохраняет в `--out-dir` 7 PNG-файлов + `harness-ui-audit.md` и `harness-ui-audit.json`.

---

## 3. Интерактивный режим: подключение `scripts/browser_mcp.py` (или `@playwright/mcp`)

Когда нужно вручную прокликать сложный пользовательский сценарий (модальные окна, ховеры, фильтрацию по ролям, переключение Raw/Markdown, ввод текста в формы), используй встроенный компактный stdio MCP-сервер `scripts/browser_mcp.py`.

Он реализует JSON-RPC 2.0 MCP поверх `stdin/stdout` и предоставляет 5 инструментов:
* `browser_open(url, width=1440, height=900)` — открывает URL и возвращает заголовок, список видимых интерактивных элементов (`selector` + текст + координаты) и ошибки консоли/сети;
* `browser_click(selector)` — кликает по CSS/Playwright-селектору;
* `browser_fill(selector, value)` — заполняет `<input>`, `<textarea>` или выбирает `<option>` в `<select>`;
* `browser_resize(width, height)` — меняет размер окна браузера на лету;
* `browser_screenshot(path)` — сохраняет PNG-скриншот текущего состояния экрана и **одновременно возвращает все геометрические аномалии вёрстки** (`layout_issues`).

### Как подключить интерактивный браузер локально (без нарушения переносимости конфигов)

Не хардкодь машинозависимые абсолютные пути пользователей в переносимых шаблонах и `SKILL.md` (чтобы `harness validate` оставался на 100% кросс-платформенным между Linux, WSL2 и macOS). По желанию подключи `browser_mcp.py` (или официальный `npx @playwright/mcp@latest --headless`) в локальной конфигурации твоего агентного CLI / `local.yaml`:

```yaml
# Пример локального подключения stdio MCP-сервера браузера в настройках CLI / local.yaml:
mcp_servers:
  ui-browser:
    command: "uv"
    args:
      - "run"
      - "--quiet"
      - "--with"
      - "playwright"
      - "python3"
      - "~/.harness/skills/ui-visual-inspector/scripts/browser_mcp.py"
```

*(Альтернатива на Node.js, если установлен `npx`: `command: "npx"`, `args: ["-y", "@playwright/mcp@latest", "--headless"]`).*

---

## 4. Обязательный протокол визуальной приёмки («До -> Правка -> После»)

1. **Сними базовый срез «До»:** запусти `inspect_ui.py` или `harness_demo_harness.py` во временную папку `/tmp/...` (соблюдай **Zero Repo Pollution** — никогда не сохраняй скриншоты внутрь рабочего git-репозитория!).
2. **Посмотри скриншоты глазами:** открой сгенерированные `.png` через `view_image` / `read_file`. Сопоставь то, что видишь на изображении, с цифрами из `audit-summary.md` / `harness-ui-audit.md`.
3. **Устрани первопричины в CSS/JS:**
   * Выравнивай интерактивные ряды едиными дизайн-токенами высоты (например, `min-height` / `height`, явный `line-height` и `align-items: center`), чтобы `<button>`, `<select>`, `<input>` и `<a class="btn">` совпадали до пикселя.
   * Защищай flex/grid-колонки через `min-width: 0`, `flex-wrap: wrap` на плотных рядах кнопок и своевременные `@media`-брейкпоинты (особенно в диапазоне `1100px–1280px`).
   * Никогда не нарушай `StrictCSP` (`script-src 'self'`, никаких внешних CDN и inline `onclick`) и всегда экранируй пользовательский/модельный текст через `escapeHTML` до конструирования HTML-тегов.
4. **Подтверди срез «После» и прибери временные файлы:** пересобери проект, повторно запусти визуальный стенд, открой обновлённые `.png` через `view_image` / `read_file`, убедись в исчезновении дефектов и отсутствии новых регрессий, после чего удали временные директории в `/tmp` при необходимости.

---

## 4. Стресс-стенд на 24 рана, 15 чатов и анти-«нейронщину» (`scripts/ui_stress_bench.py`)

Для комплексной проверки масштабируемости сайдбара (24 `Team Runs` + 15 `Chats`), реальных недельных/5h лимитов `OpenAI Codex` и `Google Antigravity`, отображения `user_message` в `Team Room`, раскрытия 8-строчного `Task Brief` (`[data-goal-brief]` / `.task-brief`) и отсутствия просочившихся сырых токенов (`team_send`, `team_ask_user`, `waiting_user`, `waiting_permission`) запускай:

```bash
python3 <skill_dir>/scripts/ui_stress_bench.py \
  --harness-bin ./bin/harness \
  --output-dir /tmp/harness-ui-stress-shots
```

Скрипт работает за `0` токенов на эфемерном порту `:0` (не трогая `:7470`), сохраняет 10 эталонных PNG-экранов (Dark/Light, `1440x900` и `1180x780`, `Cmd+K`, `Node Inspector`, `Artifacts`) и возвращает код `0` только при `passed_all: true`.

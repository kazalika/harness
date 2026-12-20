# Harness

Переносимая локальная платформа (**единый бинарник без внешних зависимостей: CLI + демон + Web UI**) для работы с ИИ-моделями через твои **подписки** (`agy` / Google One или `codex` / OpenAI).

Позволяет:
* использовать **Single Chat** как единое окно общения с любой моделью подписки (с подключением личностей, скиллов, сменой модели на ходу и кнопкой **Promote to Team**);
* собирать и запускать **автономные и интерактивные команды агентов** (`Personas + Skills + Team Topology + Budgets`) на любых кодовых и не-кодовых задачах, включая ночной `autoresearch`;
* развивать саму платформу руками агентов через встроенный мета-скилл `harness-meta` и сравнивать конфигурации команд через `harness bench`.

Подробная архитектура и протокольные детали:
* [ARCHITECTURE.md](./ARCHITECTURE.md) — техническая спецификация v2.0
* [ARCHITECTURE_REVIEW.md](./ARCHITECTURE_REVIEW.md) — независимое архитектурное ревью и матрица решений
* [docs/AGY_PROTOCOL_SPIKE.md](./docs/AGY_PROTOCOL_SPIKE.md) — эмпирическая спецификация протокола `agy acp`

---

## 1. Установка и быстрый старт

Для установки или обновления на macOS (Apple Silicon и Intel), Linux или WSL2 (amd64 и arm64) выполни одну команду

```sh
curl -fsSL https://raw.githubusercontent.com/kazalika/harness/main/install.sh | sh
```

Установщик выбирает бинарник для твоей системы, сверяет SHA-256 с файлом `SHA256SUMS` из того же релиза и устанавливает `~/.local/bin/harness`. Если этот каталог отсутствует в `PATH`, добавь `export PATH="$HOME/.local/bin:$PATH"` в профиль оболочки. При первом запуске `harness init` создаёт библиотеку `~/.harness`, при повторном сохраняет твои правки.

Путь можно изменить через `HARNESS_INSTALL_DIR`, версию закрепить через `HARNESS_VERSION=v0.2.0` (по умолчанию `latest`), инициализацию пропустить через `HARNESS_SKIP_INIT=1`. При установке через конвейер указывай переменные перед `sh`. Если бинарник недоступен, установщик попробует собрать исходники с Go 1.22+ и Git. Ошибка проверки контрольной суммы прерывает установку.

Для сборки из локальной копии выполни

```sh
git clone https://github.com/kazalika/harness.git
cd harness
./install.sh --from-source
```

Установи нужный CLI (`agy` или `codex`) и войди в аккаунт на этой машине.

```sh
harness doctor
harness ui
```

В браузере откроется локальный интерфейс на `127.0.0.1:7470`. Выбери профиль для своего CLI. В **Single Chat** можно включить **Режим Куратора**, указать рабочую папку и описать цель. Куратор поможет собрать и запустить команду. Этот режим включает полный доступ, поэтому выбирай только доверенный проект.

В **Blueprint Master** доступны светлая и тёмная темы. На чертёжных графах связи поворачивают под 90°. Потяни за границу панели артефактов, чтобы изменить её размер. Нажми на ссылку `file://` в сообщении, чтобы открыть живой просмотр файла из рабочей папки в **Code Peek**.

Для прямого запуска открой **Team Run**, выбери команду, например `compact-pair`, укажи рабочую папку, проверь права и задай цель. Следи за ходом работы в **Team Room**.

### Основные команды CLI

```bash
# Быстрый одиночный чат в терминале (в любой папке или без проекта)
harness chat -t fast
harness chat -p system-architect -C /path/to/project
# Внутри чата доступны: /model <name>, /tier <tier>, /promote <team_id>, /quit

# Проектирование новых личностей, скиллов и команд самим агентом:
harness chat -p team-designer -s harness-meta

# Запуск команды с полным доступом без запросов разрешений (Full Access):
harness run --team compact-pair --autonomy full-access -C /path/to/project \
  --goal "Добавь валидацию входных параметров и покрой unit-тестами"

# Включить Full Access для уже идущего или завершённого прогона (всей команде или конкретной роли):
harness runs autonomy <run_id> full-access
harness runs autonomy <run_id> full-access --agent coder

# Продолжить работу с уже завершившейся командой (дать следующую задачу или задать вопрос участнику):
harness runs send <run_id> "А теперь добавьте интерактивное управление с клавиатуры"
harness runs ask <run_id> --to reviewer "Почему выбран алгоритм Ляна-Барского для клиппинга?"

# Экономный профиль (использует преимущественно Gemini 4 Hydrogen для бережного расхода недельной квоты):
harness run --team feature-delivery --profile-set agy-economy -C /path/to/project \
  --goal "Спроектируй и реализуй модуль кэширования"

# Ночной автономный поиск оптимизаций (autoresearch):
harness run --team overnight-autoresearch --duration 4h --unattended -C /path/to/project \
  --goal "Найди и проверь бенчмарками способы ускорить горячий путь парсера без ухудшения читаемости кода"

# Управление запусками и сравнение эффективности разных команд на одной задаче:
harness runs list
harness bench --teams compact-pair,feature-delivery -C /path/to/project \
  --goal "Оптимизируй функцию сериализации и проверь тестами"

# Проверка всех конфигов ~/.harness на валидность и переносимость WSL <-> Mac:
harness validate
```

---

## 2. Перенос между WSL2 и macOS

Установи Harness и авторизуй CLI на каждой машине отдельно. Для переноса библиотеки скопируй из `~/.harness` файлы и каталоги `harness.yaml`, `personas/`, `skills/` и `teams/`. Сохрани резервную копию своих изменений. Оставь `state/`, `local.yaml` и `local.env` на исходной машине. Настрой локальные пути и секреты заново и выполни `harness validate`.

> На macOS во время активных командных запусков `harness` автоматически удерживает системный `caffeinate -i`, чтобы ноутбук не усыплял агентов при погасшем экране.  
> На WSL2 для многочасовых ночных прогонов при закрытых окнах терминала рекомендуется добавить `vmIdleTimeout=-1` в секцию `[wsl2]` файла `%USERPROFILE%\.wslconfig` (подробности выводит `harness doctor`).

---

## 3. Синхронизация личностей, скиллов и команд между WSL и Mac

Папка `~/.harness` подготовлена для синхронизации через приватный Git-репозиторий (`.gitignore` исключает локальные `state/`, `local.yaml` и секреты `local.env`, а `.gitattributes` принудительно держит `LF`-переводы строк для bash/python-скриптов скиллов):

```bash
cd ~/.harness
git init -b main
git add harness.yaml personas skills teams .gitignore .gitattributes
git diff --cached
git commit -m "init personal harness library"
# Добавь приватный GitHub/GitLab remote и делай git pull / git push между WSL и Mac
```

### Что уже входит в стартовую библиотеку (`~/.harness`)
В стартовой библиотеке 16 личностей (включая Куратора `curator`), 9 скиллов и 7 команд.

* `compact-pair` и `feature-delivery` помогают разрабатывать функции.
* `overnight-autoresearch` проводит автономные эксперименты.
* `universal-council` собирает мнения специалистов.
* `ui-studio` и `ui-triad` проектируют, реализуют и проверяют интерфейсы.
* `chat-ux-research-lab` исследует удобство чатов с агентами.

* **Профили моделей (`harness.yaml`):**
  * `agy-default` — `Carbon` (`frontier`), `Neon` (`reasoning` / `coder`), `Hydrogen` (`fast`);
  * `agy-economy` — бережный режим (`Neon Medium` + `Hydrogen`) для экономии недельной квоты;
  * `hybrid-agy-codex` — гибридная команда: `agy` (`Carbon` / `Neon`) на архитектуре, управлении и ревью + OpenAI `codex` (`gpt-6.3-astra`) на написании кода;
  * `codex-default` — вся команда на OpenAI `codex` (`gpt-6.3-astra` + `gpt-6.2-sol`).

---

## 4. Self-Hosting: как развивать сам Harness с помощью Harness

В корень репозитория добавлен файл [AGENTS.md](./AGENTS.md), который автоматически читают и `agy`, и `codex`, когда ты указываешь папку проекта `~/projects/harness`. В нём зашита карта пакетов и правило безопасности: агенты тестируют и собирают `./bin/harness`, **не убивая** запущенный процесс `harness ui`, внутри которого они сами работают.

Рекомендуемый цикл улучшения `harness`:
1. В шапке **Web UI** выбери профиль (например, **`hybrid-agy-codex`** или **`codex-default`**, чтобы разгрузить недельную квоту Gemini).
2. Запусти **Team Run** (например, `compact-pair` или `feature-delivery`) с `Workspace Cwd`: `~/projects/harness` и опиши желаемую фичу или правку UI/движка.
3. Когда команда завершит задачу и прогонит `make test && make build` (или ты задашь ей уточняющие вопросы прямо внизу `Team Room`), обнови установленный бинарник одной командой:
   ```bash
   cd ~/projects/harness && make install
   ```
   и перезапусти `harness ui` (`Ctrl+C` → `harness ui`), чтобы подхватить новую версию.

---

## 5. Сборка из исходников и тесты

```bash
make test     # Полный прогон unit/integration-тестов (0 токенов подписки, на MockAdapter)
make build    # Сборка ./bin/harness под текущую ОС
make cross    # Кросс-компиляция всех бинарников в ./dist/
```

[Правила подготовки и публикации релизов](docs/RELEASE.md)

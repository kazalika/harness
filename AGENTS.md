# AGENTS.md — Руководство для агентов по разработке самого Harness (Self-Hosting)

Этот репозиторий содержит исходный код мультиагентной платформы **Harness** (Go `1.22+`, `CGO_ENABLED=0`, единый статический бинарник со встроенным Web UI и стартовыми шаблонами).

## 1. Ключевые документы и структура кода

* `ARCHITECTURE.md` — архитектура платформы, модель сущностей, планировщик, безопасность и экономия квот.
* `docs/AGY_PROTOCOL_SPIKE.md` — протокол интеграции с Antigravity (`agy acp --stdio`, `agy usage --json`).
* `docs/CODEX_PROTOCOL_SPIKE.md` — протокол интеграции с OpenAI Codex (`codex exec --json` / `exec resume`).
* `cmd/harness/` — CLI (`init`, `doctor`, `validate`, `up`, `ui`, `chat`, `run`, `runs`, `bench`, `mcp-stdio`).
* `internal/config/` — загрузка и валидация `$HARNESS_HOME` (`harness.yaml`, `local.yaml`, `local.env`, `personas/`, `skills/`, `teams/`).
* `internal/store/` — файловое хранилище чатов и прогонов (`events.jsonl` с монотонным `seq`, `ArtifactBoard` с CAS-ревизиями).
* `internal/adapter/` — `BackendAdapter` (`AgyAdapter`, `CodexAdapter`, детерминированный `MockAdapter`).
* `internal/mcp/` — Streamable HTTP `/mcp` сервер координации команд и `mcp-stdio` прокси.
* `internal/engine/` — планировщик команд, `ContextHydrator`, `RWLock`, управляемые `git worktree`, гибернация процессов, бюджеты и `wrapup_reserve`.
* `internal/server/` и `web/static/` — HTTP REST + SSE сервер и встроенный автономный Web UI (`//go:embed`, строгий `CSP`, без внешних CDN и без сырого HTML в Markdown).
* `templates/` — вшитые стартовые шаблоны для `harness init` (`//go:embed`).

## 2. Обязательные правила Self-Hosting (КРИТИЧНО)

1. **НЕ убивай и НЕ перезапускай живой демон `harness ui` / `harness up` (порт `7470`)!**
   Скорее всего, твой собственный запуск (`Chat` или `Team Run`) выполняется **внутри** этого же запущенного демона `harness ui`. Вызов `pkill harness`, `killall harness` или остановка порта `7470` мгновенно оборвёт твой собственный процесс!
   * Собирай и проверяй изменения в локальный бинарник `./bin/harness` (`make test && make build` и `make cross`).
   * Если нужно протестировать новый HTTP-эндпоинт вживую — используй `httptest` / `server.New(..., Port: 0)` на эфемерном порту `:0`.
   * Для обновления системного бинарника используй атомарный `make install` (`install -m 0755 ./bin/harness ~/.local/bin/harness` безопасно подменяет inode на диске, не роняя запущенный процесс), а в финальном отчёте напиши пользователю перезапустить `harness ui`, когда он будет готов подхватить новый бинарник.
2. **Экономия подписочных квот в тестах (0 токенов):**
   * В `go test` **запрещено** делать живые сетевые/LLM-вызовы к `agy` или `codex`. Все unit и integration тесты должны работать через `MockAdapter` или локальные фейковые тестовые скрипты за `0` токенов.
3. **Кросс-платформенность (WSL2 + Linux + macOS):**
   * Никаких `CGO`-зависимостей: всегда проверяй сборку с `CGO_ENABLED=0` (`make test && make build && make cross`).
   * В файлах внутри `templates/` используй строго переводы строк `LF` (`\n`), не хардкодь машинозависимые абсолютные пути пользователя и проверяй валидацию (`./bin/harness validate`).
   * В `web/static/` не подключай внешние скрипты/стили с CDN (интерфейс обязан работать оффлайн и проходить `script-src 'self'`) и всегда экранируй HTML перед рендерингом Markdown.

## 3. Команды проверки перед завершением задачи

```bash
make test     # CGO_ENABLED=0 go test -count=1 ./...
make build    # Сборка ./bin/harness
make cross    # Проверка кросс-компиляции linux/amd64, linux/arm64, darwin/arm64, darwin/amd64
```

## 4. Обязательный протокол релизов (Release Rules)

Следуй [регламенту релизов](docs/RELEASE.md). Перед публикацией выполни `make release-check` и получи явный статус `APPROVED` от `critic-security` для публикуемого коммита. При изменениях повтори обе проверки.

GitHub Release Notes пишем строго на английском (English). Описываем только дельту относительно предыдущего релизного тега (`vPREV...vNEW`) и даём ссылку Full Changelog.

Публичный `kazalika/harness` поставляет в `templates/` только нейтральный системный скелет. Авторские личности, прикладные скиллы, команды и переносимые профили поставляем отдельно через `harness pack` в `harness-pack.tar.gz` закрытого `kazalika/harness-pack`. Личные настройки остаются локальными.

Для экономии квот выбирай абстрактные `tier` с Gemini через `agy` и OpenAI Codex через `codex`. Не закрепляй и не используй регулярно Claude или GPT внутри `agy` из-за сниженных лимитов.

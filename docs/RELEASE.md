# Правила релизов Harness

## Версия

До 1.0 используем семантическую схему `v0.MINOR.PATCH`. Новые возможности и крупные обновления интерфейса или движка увеличивают MINOR и сбрасывают PATCH в ноль. Исправления ошибок увеличивают PATCH. Единственный источник версии — `harnessVersion` в `cmd/harness/main.go`. Для значения `X.Y.Z` тег равен `vX.Y.Z`, а вывод `harness --version` равен `harness vX.Y.Z`.

## Подготовка на main

1. Проверь, что в `templates/` только 11 разрешённых файлов нейтрального системного скелета с LF. Публичный `kazalika/harness` исключает личные настройки, авторские личности, прикладные скиллы и команды. Для авторских библиотек используй `harness pack` и артефакт `harness-pack.tar.gz` в закрытом `kazalika/harness-pack`. Проверь совместимость с macOS (Apple Silicon и Intel), Linux (amd64 и arm64), WSL2 и Windows (amd64).
2. Исключи токены, ключи, файлы `.env*`, `local.env`, `local.yaml`, `session.token`, личную почту и пути к домашним каталогам пользователей из исходников, истории релиза и бинарников. Собирай с `CGO_ENABLED=0` и `-trimpath -buildvcs=false`.
3. Запусти `make release-check`. Скрипт проверяет отслеживаемые и новые неигнорируемые файлы, выполняет `make test`, `make build`, `make cross`, `sh tests/install.sh`, затем `harness init && harness validate` с чистым `HARNESS_HOME` в `/tmp` и проверяет пути в бинарниках. Скрипт также компилирует тестовые пакеты для Windows, проверяет [install.ps1](../install.ps1) статически и при наличии `pwsh` запускает офлайн-тест `tests/install_windows.ps1`. Дополнительно выполни `CGO_ENABLED=0 go vet ./...` и `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...`.
4. Проверь состав коммита и чистоту рабочего дерева. Автор, коммиттер и создатель аннотированного тега обязаны использовать только `kazalika <37236031+kazalika@users.noreply.github.com>`. Проверь обе подписи каждого коммита командой `git log --format='%h %an <%ae> %cn <%ce>' origin/main..main`.
5. До создания тега и любого пуша передай точный SHA на аудит `critic-security`. В чистом клоне аудитор повторяет проверки, запускает `make race` (отдельно с CGO и clang), проверяет историю, полный дифф, все файлы, бинарники, сервер, Web UI и скрипты установки. Публикация разрешена только после `APPROVED` в `review-security.md` для этого SHA. При любом изменении SHA, в том числе после исправления CI, повтори `make release-check` и получи новый вердикт.

## Публикация и приёмка

Разрешены только `git push origin main` и `git push origin vX.Y.Z` с конкретным тегом. Никогда не используй `--all` или `--mirror`.

1. Отправь main. На одобренном коммите повтори `make cross` и сформируй контрольные суммы с базовыми именами без префиксов и звёздочек.

   ```sh
   (cd dist && sha256sum harness-linux-amd64 harness-linux-arm64 harness-darwin-arm64 harness-darwin-amd64 harness-windows-amd64.exe > SHA256SUMS)
   ```

2. Создай аннотированный тег, сверь его SHA коммита и подпись создателя, отправь тег. Сразу создай GitHub Release с `--latest`. Приложи шесть файлов — пять бинарников из команды выше (включая `harness-windows-amd64.exe`) и `SHA256SUMS`. Оба установщика поставляются из репозитория. GitHub Release Notes пиши строго на английском (English). Описывай только дельту от предыдущего релизного тега, добавь раздел Update / Install с `harness upgrade`, `install.sh` и `install.ps1`, а также ссылку `Full Changelog: https://github.com/kazalika/harness/compare/vPREV...vNEW`.
3. Дождись успешного завершения CI на `main` и теге для одобренного SHA, включая задание `windows` на `windows-latest`. Скачай все шесть файлов по публичным URL без авторизации, побайтово сравни манифест с локальным и выполни `sha256sum -c SHA256SUMS` в каталоге загрузки. Все пять проверок должны пройти.
4. В новом каталоге под `/tmp` задай изолированные `HOME`, `HARNESS_HOME`, `HARNESS_INSTALL_DIR` и `TMPDIR`. Скачай публичный [install.sh](https://raw.githubusercontent.com/kazalika/harness/main/install.sh), выполни его через `sh` и проверь установленный бинарник по полному пути. Сравни бинарник с релизным для этой платформы. Сверь `--version` и результат `validate` (3 личности, 1 скилл, 1 команда, 0 проблем). Удали временный каталог и запиши результаты в отчёт.
5. Для локального обновления после приёмки выполни атомарный `make install` и сравни установленный файл с релизным. Работающий демон не перезапускай.

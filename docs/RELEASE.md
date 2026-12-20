# Правила релизов Harness

## Версия

До 1.0 используем семантическую схему `v0.MINOR.PATCH`. Новые возможности и крупные обновления интерфейса или движка увеличивают MINOR и сбрасывают PATCH в ноль. Исправления ошибок увеличивают PATCH. Единственный источник версии — `harnessVersion` в `cmd/harness/main.go`. Для значения `X.Y.Z` тег равен `vX.Y.Z`, а вывод `harness --version` равен `harness vX.Y.Z`.

## Подготовка на main

1. Проверь, что в `templates/` только нейтральный системный скелет с LF. Публичный `kazalika/harness` исключает личные настройки, авторские личности, прикладные скиллы и команды. Для авторских библиотек используй `harness pack` и артефакт `harness-pack.tar.gz` в закрытом `kazalika/harness-pack`. Проверь совместимость с macOS (Apple Silicon и Intel), Linux (amd64 и arm64) и WSL2.
2. Исключи токены, ключи, файлы `.env*`, `local.env`, `local.yaml`, `session.token`, личную почту и реальные пути `/home/<user>` и `/Users/<user>` из исходников, истории релиза и бинарников. Собирай с `CGO_ENABLED=0` и `-trimpath -buildvcs=false`.
3. Запусти `make release-check`. Скрипт проверяет отслеживаемые и новые неигнорируемые файлы, выполняет `make test`, `make build`, `make cross`, `sh tests/install.sh`, затем `harness init && harness validate` с чистым `HARNESS_HOME` в `/tmp` и проверяет пути в бинарниках. Поиск по шаблонам дополняет ручной аудит. Для локального обновления выполни `make install`. Работающий демон не перезапускай.
4. Проверь состав коммита и чистоту рабочего дерева. Автор, коммиттер и создатель аннотированного тега обязаны использовать только `kazalika <37236031+kazalika@users.noreply.github.com>`. Проверь обе подписи каждого коммита командой `git log --format='%h %an <%ae> %cn <%ce>' origin/main..main`.
5. До любого пуша передай точный SHA на аудит `critic-security`. Аудитор проверяет историю, полный дифф, все файлы, бинарники, сервер, Web UI и скрипт проверки. Публикация разрешена только после `APPROVED` в `review-security.md` для этого SHA. После правок повтори проверки и аудит.

## Публикация и приёмка

Разрешены только `git push origin main` и `git push origin vX.Y.Z` с конкретным тегом. Никогда не используй `--all` или `--mirror`.

1. Отправь main. На одобренном коммите повтори `make cross` и сформируй контрольные суммы с базовыми именами без префиксов и звёздочек.

   ```sh
   (cd dist && sha256sum harness-linux-amd64 harness-linux-arm64 harness-darwin-arm64 harness-darwin-amd64 > SHA256SUMS)
   ```

2. Создай аннотированный тег, сверь его SHA коммита и подпись создателя, отправь тег. В GitHub Release приложи все четыре файла `harness-<os>-<arch>` и `SHA256SUMS`. GitHub Release Notes пиши строго на английском (English). Описывай только дельту от предыдущего релизного тега, добавь команду обновления и ссылку `Full Changelog: https://github.com/kazalika/harness/compare/vPREV...vNEW`.
3. Проверь успешное завершение CI для опубликованного SHA. Заново скачай пять файлов, сравни манифест с локальным и выполни `sha256sum -c SHA256SUMS` в каталоге загрузки.
4. В новом каталоге под `/tmp` задай изолированные `HOME`, `HARNESS_HOME` и `HARNESS_INSTALL_DIR`. Скачай публичный [install.sh](https://raw.githubusercontent.com/kazalika/harness/main/install.sh), выполни его через `sh` и проверь установленный бинарник по полному пути. Сверь `--version`, результат `validate` и состав библиотеки с README. Удали временный каталог и запиши результаты в отчёт.

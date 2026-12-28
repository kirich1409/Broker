# Resource Broker через Homebrew

**Готовой формулы пока нет.** Для установки сейчас используйте [сборку из исходников](USER_GUIDE.md). Для [#76](https://github.com/kirich1409/Broker/issues/76) подготовлен генератор. Приёмка из GitHub Releases требует [публикации подписанного архива](RELEASE.md#защищённый-выпуск). Для обновления нужны две опубликованные версии.

## Установка после публикации формулы

Нужны Apple Silicon, macOS 15.8.3 или новее и работающий Homebrew. Сам проект служит [tap](https://docs.brew.sh/Taps), поэтому при подключении укажите полный URL. Проверьте содержимое `Formula/resource-broker.rb` до выдачи [доверия только этой формуле](https://docs.brew.sh/Tap-Trust).

```sh
formula=kirich1409/broker/resource-broker
brew tap kirich1409/broker https://github.com/kirich1409/Broker.git
brew trust --formula "$formula"
brew install "$formula"
rb="$(brew --prefix)/opt/resource-broker"
"$rb/bin/broker" --version
```

Homebrew сверяет SHA-256 загружаемого архива при установке и обновлении. Формула не требует Go, Python и Node.js. Свои интерпретаторы и внешние инструменты нужны только выбранным интеграциям. Служба, хук и навык автоматически не подключаются.

Для настроек используйте стабильный путь `$rb` из примера. В TOML или JSON подставляйте полный путь. Каталог конкретной версии в Cellar поменяется при обновлении.

| Путь от `$rb` | Содержимое |
|---|---|
| `bin/broker` | Ссылка на `libexec/broker`. Команда также доступна в `$(brew --prefix)/bin` при успешной привязке |
| `libexec/providers/` | `android.py`, `android_adb.py`, `android_emulator.py`, `android_images.py`, `utm.py`, `chrome.cjs`, `local-slot.cjs`, `preview.cjs` |
| `libexec/skills/resource-broker/SKILL.md` | Навык |
| `libexec/examples/codex-hooks/` | Скрипт `gradle_guard.py` и пример `hooks.json` |
| `libexec/` | Также `LICENSE`, `THIRD_PARTY_NOTICES`, `SHA256SUMS`, `smoke.sh` |

Для [автозапуска](SERVICE.md) используйте `"$rb/bin/broker" service enable`. Перед обновлением или удалением дождитесь завершения задач и аренд, выполните `"$rb/bin/broker" service disable` для LaunchAgent или `"$rb/bin/broker" service stop` для ручного запуска. Проверьте статус, сохраните копию остановленного профиля и прежний проверенный комплект для отката. Проверьте, какой бинарник используют агенты, особенно если ранее выполняли `make install`. Для обновления выполните `brew upgrade "$formula"`, сверьте `"$rb/bin/broker" --version` и совместимость схемы, затем запустите службу заново.

Для удаления используйте `brew uninstall "$formula"`. Профиль `~/.resource-broker` сохраняется. При отключённой очистке (`HOMEBREW_NO_INSTALL_CLEANUP=1`) в Cellar могут остаться предыдущие версии даже после удаления ссылки на `broker`. Проверьте `brew list --versions "$formula"`. Если хотите удалить **все оставшиеся версии этой формулы**, выполните `HOMEBREW_NO_AUTOREMOVE=1 brew uninstall --force "$formula"` ([справка Homebrew](https://docs.brew.sh/Manpage)). Если больше не нужен tap, выполните `brew untrust --formula "$formula"` и `brew untap kirich1409/broker`.

## Обновить формулу после выпуска

На Mac в отдельной ветке по правилам [CONTRIBUTING](../CONTRIBUTING.md) укажите существующий тег `TAG` вида `vX.Y.Z`, полный SHA коммита выпуска `COMMIT`, ожидаемый `APPLE_TEAM_ID` и `DIGEST` из одобренной проверки кандидата. Сумма рядом с файлом сама по себе не подтверждает подлинность.

```sh
python3 -B scripts/homebrew.py generate --tag "$TAG" --commit "$COMMIT" \
  --sha256 "$DIGEST" --team-id "$APPLE_TEAM_ID"
```

[Генератор](../scripts/homebrew.py) получает `broker-<тег>-darwin-arm64.tar.gz` и `.sha256` только по пути `https://github.com/kirich1409/Broker/releases/download/<тег>/`. Он проверяет утверждённую сумму, состав, Mach-O, подпись и онлайн-билет, затем вывод `--version`. Статические файлы берутся из утверждённого архива. Текущая ветка может содержать более новые исходники. При изменении состава требуется ревью списка файлов.

Результат — `Formula/resource-broker.rb` с точной версией и SHA-256. Замена релиза с тем же номером и понижение версии запрещены. Проверьте diff по [правилам Homebrew](https://docs.brew.sh/Formula-Cookbook), повторите команду с `--check` для сверки без записи и откройте PR. Генератор не запускает Git или Homebrew. В PR приложите результаты проверки на чистом Mac и ссылки на выпуск и его SHA.

## Локальная репетиция

**Для сопровождающих.** Команда `brew test` может автоматически включить режим разработчика Homebrew. Для обычной установки она не требуется. Тест проверяет ссылку на бинарник, его SHA-256, 15 внутренних сумм, права `smoke.sh`, версию и коммит.

Только на одноразовом стенде с отдельным Homebrew и без подключённого `kirich1409/broker`. Не размещайте сам Homebrew в `/private/tmp` из-за ограничений песочницы. Для архивов временный каталог подходит. Подготовьте два собственных доверенных архива с возрастающими синтетическими версиями. Для каждого укажите `TAG`, `COMMIT`, `DIGEST` и путь `ARCHIVE`. Репетиция запускает `--version` без проверки Apple. Не используйте чужие файлы.

```sh
export HOMEBREW_NO_AUTO_UPDATE=1
formula=kirich1409/broker/resource-broker
brew tap-new --no-git kirich1409/broker
target="$(brew --repository kirich1409/broker)/Formula/resource-broker.rb"
python3 -B scripts/homebrew.py rehearse --tag "$TAG" --commit "$COMMIT" \
  --sha256 "$DIGEST" --archive "$ARCHIVE" --output "$target"
brew trust --formula "$formula"
brew install "$formula"
brew test "$formula"
```

Для второй версии повторите `rehearse` с новым архивом и прежним `target`, затем выполните обновление и проверку. В этом режиме создаётся локальная формула с `file://` только вне проекта. Не публикуйте её. Тесты генератора `python3 -B scripts/test_homebrew.py` не требуют сети или Homebrew.

### Результаты локальной репетиции

На macOS 27.0.1 arm64 проверили временную копию Homebrew из исходников `33bbbc4def695e66f0e51efc9a902449e9fdbbbd` с отдельными префиксом, Cellar, кешами, HOME и профилем. Использовали настоящие CLI из локальных архивов синтетических тегов `v0.0.74` → `v0.0.75` одного коммита `7c4e63a00c0c2fbf9d5930362722811b2d71c9d3`.

Оба варианта подключения, локальный Git tap с явным URL и `tap-new --no-git`, прошли установку, тест, обновление, повторный тест и удаление. В обеих версиях совпали байты и права всех 16 файлов, отработали `capabilities` и `run build`. Профиль и история сохранились. С пустыми кешами Homebrew отклонил повреждённые архивы при установке и обновлении, сохранив предыдущую версию. При штатной очистке после удаления версий в Cellar не осталось, при отключённой сохранилась предыдущая. Проверка не охватывает скачивание подписанного публичного выпуска.

## Проверка на чистом Mac для сопровождающих

Для каждой версии проверьте `brew test` и выполните команду через установленный CLI. В первом терминале один раз создайте временный профиль и сохраните выведенный путь.

```sh
rb="$(brew --prefix)/opt/resource-broker"
lab=$(mktemp -d /private/tmp/rb-tap.XXXXXXXX)
mkdir -m 700 "$lab/state" "$lab/work"
printf '[pools.compute]\ncapacity = 1\n[workloads.build]\npool = "compute"\n' > "$lab/state/broker.toml"
shasum -a 256 "$lab/state/broker.toml" > "$lab/profile.sha256"
echo "$lab"
```

Для каждой версии запустите в первом терминале `"$rb/bin/broker" serve --state-dir "$lab/state"`. Во втором терминале задайте те же `rb` и `lab`.

```sh
"$rb/bin/broker" capabilities --state-dir "$lab/state"
"$rb/bin/broker" run build --state-dir "$lab/state" --root "$lab/work" -- /bin/echo ready
```

Убедитесь, что есть класс `build`, команда напечатала `ready` и завершилась с кодом 0. Остановите `serve` через Ctrl+C. После обновления и удаления проверьте `shasum -a 256 -c "$lab/profile.sha256"` и сохранность истории в `$lab/state/broker.sqlite`. Для публичной версии также проверьте подпись и билет через `codesign --verify --strict --check-notarization "$rb/libexec/broker"` до удаления. Отдельно подтвердите отказ Homebrew при повреждении локального архива до установки. В результатах разделяйте локальную репетицию и загрузку опубликованного файла.

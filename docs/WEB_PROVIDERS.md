# Превью веб-сборки и Chrome на Resource Broker 0.1.0

Два внешних процесса подключаются независимо. Для каждого ключа TOML доступен один слот. Брокер по-прежнему управляет очередью, подтверждением и TTL. Установка Simlock не требуется.

| Тип | Что запускается после confirm | Поля connection |
|---|---|---|
| `preview` | [Сервер статических файлов](../providers/preview.cjs) на 127.0.0.1 со свободным портом и случайным префиксом | `directory`, `url` |
| `browser` | [Отдельный headless Chrome](../providers/chrome.cjs) через Playwright с временным профилем | `wsEndpoint` для `chromium.connect` |

## Быстрая проверка

Запускайте из корня проекта. Нужен собранный `./broker`, Node.js 22 или новее и установленный Google Chrome. Для браузера нужен модуль Playwright с поддержкой `launchServer({host})`. Используйте одинаковую версию в клиенте и драйвере. Пример установки в отдельный каталог для пользователя, у которого модуля ещё нет:

```sh
npm install --prefix "$HOME/.local/share/resource-broker/web" playwright
export NODE_PATH="$HOME/.local/share/resource-broker/web/node_modules"
node scripts/web_providers_smoke.cjs
```

[Сценарий](../scripts/web_providers_smoke.cjs) создаёт временный профиль, отправляет два составных запроса и подтверждает первый. Chrome нажимает кнопку на настоящей HTML-странице. Проверяются закрытие старого URL, отсутствие файлов и открытых контекстов у второго клиента, возврат первой пары и истечение TTL второй. В локальном прогоне использованы Node 26.15.1 и уже установленный Playwright 1.64.0-alpha-1790635538000.

## Рабочий профиль

Добавьте к существующему `broker.toml` нужные секции. Подставьте абсолютные пути и запускайте serve из окружения с нужным NODE_PATH. Перезапускайте координатор только после возврата аренд.

```toml
[providers.preview]
command = "node"
args = ["/absolute/path/to/providers/preview.cjs"]

[providers.chrome]
command = "node"
args = ["/absolute/path/to/providers/chrome.cjs"]
```

Сначала соберите сайт. Вызовите MCP `acquire` с уникальным request-id и таким набором needs или используйте CLI.

```sh
./broker acquire --need '{"type":"preview"}' --need '{"type":"browser"}'
```

При `queued` ждите по acquire-id. Подтвердите `offered` и сохраните талон [по инструкции](API.md#два-ресурса-и-талон). Скопируйте только публичный результат сборки в `preview.connection.directory`. Каталог изначально пустой. Для проверки с талоном используйте `broker run build --lease-file "$GRANT" --root "$PWD" -- node check.cjs`. Пример содержимого check.cjs для готового статического сайта с каталогом dist:

```js
const { chromium } = require('playwright')
const fs = require('node:fs/promises')
async function check() {
  const targets = JSON.parse(process.env.BROKER_TARGETS)
  const {preview, browser} = Object.fromEntries(targets.map(t => [t.type, t.connection]))
  await fs.cp('dist', preview.directory, {recursive:true})
  const client = await chromium.connect(browser.wsEndpoint)
  try {
    const page = await client.newPage()
    const response = await page.goto(preview.url)
    if (!response.ok()) throw Error('Preview failed')
    console.log(await page.title())
  } finally {
    await client.close()
  }
}
check().catch(() => { process.exitCode = 1 })
```

Всегда возвращайте пару через `broker release --lease-file "$GRANT"` даже при ошибке проверки. При прямой работе без привязанной команды продлевайте TTL. Не сохраняйте URL и WebSocket в общедоступных логах. Доступ к WebSocket даёт управление браузером.

## Ограничения

- Для доверенных локальных агентов. Превью предназначено для статических файлов с относительными ссылками. Сервер отклоняет скрытые пути, симлинки и жёсткие ссылки. Он не запускает npm, не обрабатывает серверный рендеринг и не заменяет песочницу. Не копируйте рабочее дерево с секретами. При возврате весь каталог этой выдачи удаляется.
- Это временные сервисы. Они не гарантируют сохранение соединения после остановки брокера. [Общий обработчик](../providers/local-slot.cjs) сохраняет active.json до запуска. При аварийном завершении провайдера или неоднозначной ошибке старта слот остаётся недоступным. Для восстановления остановите выдачу, проверьте завершение именно этого процесса и его сервиса, сохраните нужные результаты и очистите только принадлежащий этой выдаче временный каталог. Только после проверки уберите соответствующий active.json из BROKER_PROVIDER_DIR и перезапустите координатор для сверки. Не удаляйте записи SQLite.

# Docker Logs to MAX

![Шура и логи Docker Compose](docs/banner.avif)

[![Latest Release](https://img.shields.io/github/v/release/TupiNUMBooR/docker-logs-to-max)](https://github.com/TupiNUMBooR/docker-logs-to-max/releases)
[![Release Date](https://img.shields.io/github/release-date/TupiNUMBooR/docker-logs-to-max)](https://github.com/TupiNUMBooR/docker-logs-to-max/releases/latest)
[![Build](https://img.shields.io/github/actions/workflow/status/TupiNUMBooR/docker-logs-to-max/release.yml?label=build&logo=githubactions)](https://github.com/TupiNUMBooR/docker-logs-to-max/actions/workflows/release.yml)

[![Top Lang](https://img.shields.io/github/languages/top/TupiNUMBooR/docker-logs-to-max?logo=go)](src)
[![MIT](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

Собирает логи контейнеров одного проекта Docker Compose и отправляет их в MAX. Все строки идут в отладочный чат пачками. Второй чат получает предупреждения и ошибки с соседними строками лога, явные уведомления `[ALERT]` и `[SUCCESS]`, а также сообщения о запуске и остановке сервиса.

Для пачки с ошибкой в чат алертов сначала идут новые строки перед ошибкой (по умолчанию до 10), затем отдельное сообщение с самой ошибкой в первой строке и последующими логами. Если предыдущих строк нет, отправляется только сообщение с ошибкой. Строки уже поставленной в очередь пачки больше не попадают в контекст следующих ошибок. Слишком длинные части пачки с ошибкой сокращаются до лимита MAX. Полные логи остаются в отладочном чате.

## Настройка

Понадобятся Docker с Compose, токен MAX-бота и два чата, в которые бот может писать. Создайте `.env` рядом с `compose.yml` и подставьте свои значения.

```dotenv
MAX_BOT_TOKEN=your-max-bot-token
MAX_DEBUG_CHAT_ID=-123
MAX_ALERT_CHAT_ID=-456
```

## Пример

```sh
docker compose up --build
```

Контейнер `example` один раз выведет строки `INFO`, `WARN`, `ERROR`, `ALERT` и `SUCCESS`. Уведомления появятся в чате алертов, а пачка со всеми строками — в отладочном чате примерно через минуту.

Чтобы повторить пример, выполните в другом терминале:

```sh
docker compose restart example
```

## Подключение к своему проекту

Добавьте сервис в `compose.yml` вашего приложения и задайте переменные MAX в его `.env`.

```yaml
services:
  docker-logs-to-max:
    image: ghcr.io/tupinumboor/docker-logs-to-max:latest
    restart: unless-stopped
    environment:
      MAX_BOT_TOKEN: ${MAX_BOT_TOKEN}
      MAX_DEBUG_CHAT_ID: ${MAX_DEBUG_CHAT_ID}
      MAX_ALERT_CHAT_ID: ${MAX_ALERT_CHAT_ID}
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
```

Сервис узнаёт имя проекта по метке своего контейнера и через Docker socket читает логи контейнеров с той же меткой.
После обрыва чтение возобновляется с небольшим перекрытием по времени. Сервис дочитывает доступные Docker строки и отбрасывает уже прочитанные повторы.

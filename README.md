# termigram-server-go

Сервер месенджера Termigram на Go.

> **Цей код повністю перекладено з NestJS (TypeScript) на Go.** Оригінал —
> [termigram-server](https://github.com/YaroslavRostanets/termigram-server). Функції, поведінка і тексти відповідей
> ті самі; це перевіряють спільні наскрізні тести, які проходять обидва сервери.

Протокол, змінні середовища, схема БД і формат даних у Redis не змінились, тож клієнт
([termigram-client](https://github.com/YaroslavRostanets/termigram-client)) працює з будь-яким із двох серверів,
а міняти їх місцями можна на тій самій базі. Одночасно з одним `MQTT_TOPIC_PREFIX` їх запускати не можна:
на кожен запит відповіли б обидва.

| Роль | NestJS | Go |
|---|---|---|
| Модулі, DI, запуск і зупинка | `@nestjs/core` | `uber/fx` (`internal/app`) |
| ORM | TypeORM | Bun, моделі в `internal/db/models.go` |
| Драйвери БД | `pg`, `sqlite3` | `pgx`, `modernc.org/sqlite` |
| MQTT | `mqtt` | `eclipse/paho.mqtt.golang` |
| Redis | `ioredis` | `go-redis` |
| Події `msg.*` | `EventEmitter2` | типізований `switch` у `internal/dispatcher` |

Запити однієї сесії виконуються строго по черзі, різних — паралельно (`internal/queue`).

## Запуск

```powershell
go run ./cmd/server            # налаштування з .env, див. .env.example; без нього — SQLite у data\
go run ./cmd/server migrate    # лише створити схему БД
.\proto.bat                    # перегенерувати pb\ зі схем ..\termigram-server\schema
```

Порожню базу сервер створює сам. Базу старої версії він не оновлює: для цього один раз запустіть міграції
NestJS-сервера (`node dist/migrate`).

## Docker

Файли compose тут лише підміняють образ сервера в однойменних файлах `termigram-server`. Приклад для HA, з теки
`termigram-server` (для інших режимів — `docker-compose.yml` чи `docker-compose.lite.yml` і відповідний env-файл):

```bash
docker build -t termigram-server-go ../termigram-server-go
docker compose --env-file .env.ha -f docker-compose.ha.yml -f ../termigram-server-go/docker-compose.ha.yml up -d --no-build
docker compose --env-file .env.ha -f docker-compose.ha.yml up -d --no-build   # назад на NestJS
```

Без Docker на комп'ютері: `PI_HOST=pi@<адреса> ./deploy.sh` збирає сервер тут і запускає його на Raspberry Pi
замість NestJS (режим HA). Назад — `../termigram-server/deploy-dev.sh`.

## Тести

```powershell
go test ./...                                              # зокрема наскрізні: сервер, брокер у пам'яті, SQLite
$env:E2E_POSTGRES = 'user:password@127.0.0.1:5432'         # два екземпляри, PostgreSQL і Redis; створює тимчасову базу
$env:E2E_SERVER = 'node D:/projects/termigram/termigram-server/dist/main'   # ті самі тести проти NestJS
```

## Порівняння швидкодії

- На Raspberry Pi: `termigram-client/benchmarks`. Запустіть потрібний сервер, а результат збережіть під окремою
  назвою: `RUN_NAME=ha_go ./benchmarks/run_benchmark.sh ha`.
- На цьому комп'ютері: `$env:E2E_LOAD = 1; go test -count=1 -run TestLoad -v ./internal/e2e`, із `E2E_SERVER` — для NestJS.
  Брокер і генератор ділять процесор із сервером, тож результати коливаються: робіть по кілька запусків.

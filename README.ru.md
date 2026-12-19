<p align="center">
  <img src="docs/assets/logo.png" alt="Логотип mautrix-max" width="112" height="112" />
</p>

<h1 align="center">mautrix-max</h1>

<p align="center">
  <a href="README.md">English</a> | <b>Русский</b>
</p>

<p align="center">
  <a href="https://github.com/papaklim/mautrix-max/actions/workflows/ci.yml"><img src="https://github.com/papaklim/mautrix-max/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <img src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.25+">
  <img src="https://img.shields.io/badge/Matrix-AppService%20%7C%20MSC2409%20%7C%20MSC3202-000000?logo=matrix" alt="Matrix E2EE">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue.svg" alt="License: AGPL-3.0"></a>
</p>

Многопользовательский мост **Matrix <-> MAX** на языке Go, построенный на [mautrix-go](https://github.com/mautrix/go) и собственной реализации бинарного WebSocket-протокола MAX (`pkg/maxgo`).

Мост связывает личные диалоги, групповые чаты, каналы, «Избранное», медиафайлы, реакции, опросы, статусы набора/онлайна и закрепленные сообщения с нативным сквозным шифрованием **Matrix E2EE (Megolm/Olm)** и интерактивной **SAS-верификацией** для Element и Element X.

---

## Содержание

- [Как это работает](#как-это-работает)
- [Скриншоты](#скриншоты)
- [Матрица возможностей и ограничения](#матрица-возможностей-и-ограничения)
- [Требования](#требования)
- [Быстрый старт (Docker Compose)](#быстрый-старт-docker-compose)
- [Сборка из исходников](#сборка-из-исходников)
- [Справочник конфигурации](#справочник-конфигурации)
- [Руководство пользователя и команды бота](#руководство-пользователя-и-команды-бота)
- [Решение проблем и FAQ](#решение-проблем-и-faq)
- [Разработка и использование `pkg/maxgo`](#разработка-и-использование-pkgmaxgo)
- [Документация](#документация)
- [Отказ от ответственности и лицензия](#отказ-от-ответственности-и-лицензия)

---

## Как это работает

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-ru-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-ru-light.svg">
    <img alt="Архитектура mautrix-max" src="docs/assets/architecture-ru-light.svg" width="100%">
  </picture>
</p>

- **Прямой бинарный протокол (`pkg/maxgo`)**: работает напрямую с `wss://api.oneme.ru/websocket` через 10-байтовые фреймы MsgPack + LZ4 (не требует официального Bot API).
- **Мульти-тенантная изоляция**: у каждого пользователя Matrix собственное WebSocket-подключение к MAX, изолированная комната управления, персональный Matrix Space и раздельные портальные комнаты `(chat_id, receiver_mxid)`.
- **Браузерная авторизация по требованию**: Headless Chromium (`chromedp`) запускается только на время входа или регистрации, чтобы пройти капчу VK ID, ввести SMS-код и облачный пароль 2FA изолированно для каждого пользователя.

---

## Скриншоты

<table>
  <tr>
    <td align="center" width="50%">
      <img src="docs/assets/screenshot-space.jpg" alt="Персональный MAX Space и порталы с бейджем в Element X" width="320" /><br />
      <sub>Персональный Matrix Space с чатами, каналами и «Избранным» в Element X (аватары с бейджем MAX)</sub>
    </td>
    <td align="center" width="50%">
      <img src="docs/assets/screenshot-bot.jpg" alt="Верифицированный E2EE-чат управления с MAX Ботом" width="320" /><br />
      <sub>Верифицированный E2EE-чат управления (<code>MAX Бот</code>) со справкой и командами</sub>
    </td>
  </tr>
</table>

---

## Матрица возможностей и ограничения

| Возможность | MAX -> Matrix | Matrix -> MAX | Примечания |
|---|:---:|:---:|---|
| Личные чаты, группы, каналы, «Избранное» | Да | Да | Персональный Matrix Space для каждого пользователя |
| Форматирование текста (жирный, курсив, код, ссылки и др.) | Да | Да | Корректный пересчет смещений UTF-16 из MAX |
| Ответы (реплаи) и цитаты | Да | Да | Сопоставление через таблицу `message_mappings` |
| Пересланные сообщения | Да | Ограничено | Определяет исходного автора или канал |
| Редактирование (`m.replace`) | Да | Да | Дедупликация по изменению текста |
| Удаление / отзыв сообщений | Да | Да | Опциональный режим `preserve_deleted_messages` |
| Фотографии и медиа-альбомы | Да | Да | Автоконвертация в JPEG и удаление EXIF |
| Видео | Да | Да | Генерация превью-постера и длительности через `ffmpeg` |
| Документы и произвольные файлы | Да | Да | Настраиваемые лимиты размера |
| Голосовые сообщения (MSC3245) | Да | Да | С построением аудио-осциллограммы (waveform) |
| Стикеры и геолокация | Да | Ограничено | Корректное отображение в клиентах Matrix |
| Реакции (`m.reaction`) | Да | Да | Установка, замена и снятие |
| Нативные опросы (MSC3381) | Да | Да | Обновление голосов в реальном времени |
| Закрепленные сообщения | Да | Да | Синхронизация с `m.room.pinned_events` |
| Набор текста (`m.typing`) и онлайн (`m.presence`) | Да | Да | Статус присутствия и время последнего визита |
| Аватары комнат с бейджем MAX | Да | — | Дедупликация по SHA-256 при ротации `?r=` URL CDN |
| Сквозное шифрование E2EE (Megolm/Olm) | Да | Да | MSC2409/MSC3202, SAS-верификация, кросс-подпись |
| Поиск контактов и публичных каналов | Да | — | По номеру телефона и по ключевым словам |
| Аудио/видеозвонки MAX | Нет | Нет | Входящие звонки отображаются системным уведомлением |
| Double-puppeting | Нет | Нет | Классическая схема бот + виртуальные ghost-пользователи |

---

## Требования

- **Homeserver Matrix**: Synapse (проверено на v1.111+ с Authenticated Media MSC3916) с поддержкой `de.sorunome.msc2409.push_ephemeral` и `org.matrix.msc3202`.
- **База данных**: PostgreSQL 15+ (рекомендуется) или SQLite3.
- **Ресурсы (Docker)**: ~150 МБ RAM в простое; пиково ~400–600 МБ RAM на время работы Headless Chromium при входе.
- **Сборка из исходников**: Go 1.25+, CGO (`gcc`/`g++`), `libolm-dev`, `ffmpeg` и `chromium` (для веб-входа).

---

## Быстрый старт (Docker Compose)

### 1. Загрузка готового образа (или локальная сборка)

Готовые multi-arch образы (`linux/amd64`, `linux/arm64`) публикуются в GitHub Container Registry:

```bash
docker pull ghcr.io/papaklim/mautrix-max:latest
```

Либо соберите образ локально из исходников:

```bash
git clone https://github.com/papaklim/mautrix-max.git
cd mautrix-max
docker build -t ghcr.io/papaklim/mautrix-max:latest .
```

### 2. Настройка и генерация `registration.yaml`

Создайте каталог данных, скопируйте [config.example.yaml](config.example.yaml) и пропишите свои `homeserver.address`, `homeserver.domain`, `bridge.database` и `bridge.permissions`:

```bash
mkdir -p data
cp config.example.yaml data/config.yaml
# Отредактируйте data/config.yaml
```

Сгенерируйте файл регистрации для Synapse (отсутствующие `as_token`, `hs_token` и `bridge.encryption.passphrase` будут автоматически созданы через `crypto/rand` и сохранены в `data/config.yaml`):

```bash
docker run --rm -v "$(pwd)/data:/data" ghcr.io/papaklim/mautrix-max:latest \
  -g -c /data/config.yaml -r /data/registration.yaml
```

> [!IMPORTANT]
> Контейнер работает от непривилегированного пользователя `mautrix` (UID/GID `1000`). Убедитесь, что каталог `./data` на хосте доступен на запись для UID `1000` (`chown -R 1000:1000 ./data`).

### 3. Подключение AppService в Synapse

Скопируйте `data/registration.yaml` в каталог конфигурации Synapse (образец — [registration.example.yaml](registration.example.yaml)) и добавьте его в `homeserver.yaml`:

```yaml
app_service_config_files:
  - "/path/to/registration.yaml"
```

Перезапустите Synapse, чтобы он подхватил регистрацию моста.

### 4. Запуск моста

Используйте [docker-compose.example.yml](docker-compose.example.yml) как готовый шаблон:

```bash
cp docker-compose.example.yml docker-compose.yml
docker compose up -d
docker compose logs -f mautrix-max
```

---

## Сборка из исходников

```bash
# Зависимости Debian / Ubuntu
sudo apt-get install -y libolm-dev gcc g++ ffmpeg chromium

# Зависимости macOS
brew install olm ffmpeg

# Сборка бинарника (на macOS укажите CGO_CFLAGS/CGO_LDFLAGS к Homebrew libolm)
CGO_ENABLED=1 go build -o mautrix-max ./cmd/mautrix-max

# Генерация registration.yaml и запуск
./mautrix-max -g -c config.yaml -r registration.yaml
./mautrix-max -c config.yaml
```

---

## Справочник конфигурации

Полный пример конфигурации: [config.example.yaml](config.example.yaml).

### Основные параметры `config.yaml`

| Секция / Ключ | Обяз. | Описание |
|---|:---:|---|
| `homeserver.address` | Да | Внутренний или внешний URL Synapse (например, `http://matrix-synapse:8008`) |
| `homeserver.domain` | Да | Домен сервера Matrix (например, `example.com`) |
| `homeserver.admin_token` | Нет | Опциональный Admin-токен Synapse для команд полной очистки комнат/медиа |
| `appservice.address` | Да | Адрес, по которому Synapse стучится в мост (`http://mautrix-max:29318`) |
| `appservice.as_token` / `hs_token` | Да | Токены AppService из `registration.yaml` (проверяются на старте, плейсхолдеры запрещены) |
| `appservice.bot_local` / `bot_device_id` | Нет | Локальное имя бота (`maxbot`) и ID E2EE-устройства (`MAX_BRIDGE_BOT`) |
| `bridge.database` | Да | URI PostgreSQL или `sqlite:/data/mautrix-max.db` |
| `bridge.permissions` | Да | Карта прав по MXID, домену или `*`: `admin`, `user`, `relay`, `deny` |
| `bridge.encryption.allow` / `default` | Нет | Включение E2EE (`allow`) и автоматическое шифрование новых порталов (`default`) |
| `bridge.encryption.passphrase` | При E2EE | Парольная фраза для криптохранилища (или env `CRYPTO_PASSPHRASE`) |
| `bridge.encryption.min_trust_level` | Нет | Минимальный уровень доверия устройств: `unverified`, `cross-signed-untrusted`, `cross-signed-tofu`, `cross-signed-verified`, `verified` |
| `bridge.encryption.allow_key_sharing` | Нет | Разрешать ответы на `m.room_key_request` других устройств (по умолчанию `false`) |
| `bridge.avatar_badge` | Нет | Накладывать бейдж MAX на аватары портальных комнат (по умолчанию `true`) |
| `bridge.preserve_deleted_messages` | Нет | Зачеркивать удаленные в MAX сообщения вместо полного отзыва в Matrix |
| `logging.level` / `logging.format` | Нет | Уровень `debug`/`info`/`warn`/`error` и формат `console` или `json` |
| `sync.manual_portals` | Нет | Подключать чаты только по команде пользователя. Имеет приоритет над `create_*` и включает `lazy_ghosts`. По умолчанию `false`. |
| `sync.lazy_ghosts` | Нет | Отключает массовую регистрацию контактов и участников групп. Реакции и отметки о прочтении используют только уже активные аккаунты. По умолчанию `false`. |
| `sync.create_dms` / `create_groups` / `create_channels` | Нет | Автосоздание комнат при входе или выборочное создание через `создать` |
| `sync.limit` / `initial_history_count` | Нет | Количество чатов при синхронизации и глубина начального бэкфилла |

### Флаги CLI и переменные окружения

| Флаг CLI | Переменная окружения | Назначение |
|---|---|---|
| `-c`, `-config <path>` | — | Путь к `config.yaml` (по умолчанию `config.yaml`) |
| `-g`, `-generate-registration` | — | Сгенерировать `registration.yaml` (и заполнить пустые токены в `config.yaml`) и выйти |
| `-r`, `-registration <path>` | — | Путь выходного файла для `-g` (по умолчанию `registration.yaml`) |
| `-homeserver <url>` | `HOMESERVER_URL` | Переопределить `homeserver.address` |
| — | `HOMESERVER_DOMAIN` | Переопределить `homeserver.domain` |
| `-appservice <url>` | `APPSERVICE_URL` | Переопределить `appservice.address` |
| `-port <port>` | — | Порт HTTP-сервера для транзакций Synapse (по умолчанию `29318`) |
| `-reset-e2ee` | — | Удалить устройство бота на Synapse и сбросить локальное E2EE-хранилище |
| — | `APPSERVICE_AS_TOKEN` / `APPSERVICE_HS_TOKEN` | Переопределить токены AppService |
| — | `DATABASE_URL` | Переопределить `bridge.database` |
| — | `CRYPTO_PASSPHRASE` | Переопределить `bridge.encryption.passphrase` |
| — | `SYNAPSE_ADMIN_TOKEN` | Переопределить `homeserver.admin_token` |
| — | `LOG_LEVEL` | Переопределить `logging.level` (`debug`, `info`, `warn`, `error`) |

---

## Руководство пользователя и команды бота

### 1. Вход и верификация E2EE

1. Откройте личный диалог с `@maxbot:<ваш-домен>` в Element / Element X.
2. Отправьте `вход +79991234567` (или `регистрация +79991234567` для создания нового аккаунта).
3. Мост запустит изолированную сессию Headless Chromium, автоматически пройдет капчу VK ID и при необходимости пришлет скриншоты шагов в зашифрованный чат.
4. Когда придет код, отправьте `код 123456` (мост автоматически удалит сообщение с кодом из истории Matrix через 1 секунду).
5. Если включен облачный пароль 2FA, отправьте `пароль <ваш_пароль>` (сообщение также автоматически удаляется).
6. После входа подтвердите запрос **SAS-верификации** от `@maxbot` (или вызовите команду `верификация`), чтобы Element X пометил устройство моста как доверенное и обновил Megolm-сессии.

### 2. Выбор чатов для переноса

Флаги `sync.create_*` управляют начальной синхронизацией. Даже когда они выключены, новое сообщение или реакция могут создать комнату. Для ручного выбора включите `sync.manual_portals: true` и запросите список командой `чаты`.

В ручном режиме мост сохраняет сведения о чатах для списка. До подключения он пропускает сообщения, реакции и историю, в том числе для «Избранного». Существующие привязки сохраняются. Явное открытие диалога, вступление в группу или подписка через бота тоже могут подключить комнату.

- `создать 1` — создать комнату для чата №1 из списка
- `создать 1, 3, 5` — создать несколько комнат сразу
- `создать 1-4` — создать комнаты по диапазону номеров
- `создать работа` — создать комнату по части названия
- `скрыть 1` — отключить комнату в Matrix и сохранить переписку в MAX

Мост может создавать аккаунты Matrix для авторов новых сообщений и загруженной истории в подключённых чатах. Лимита на число авторов нет. Ранее созданные аккаунты сохраняются. В режиме `lazy_ghosts` некоторые реакции и отметки о прочтении могут не отображаться, пока автор не проявит активность после перезапуска моста.

### 3. Справочник команд

#### Команды в комнате управления (чат с `@maxbot`)

| Команда | Описание |
|---|---|
| `помощь` | Показать справку по всем командам |
| `статус` | Состояние WebSocket, авторизации, активных комнат и E2EE |
| `вход <номер>` / `регистрация <номер>` | Запуск браузерного входа или регистрации |
| `код <код>` / `пароль <пароль>` | Передать SMS-код или облачный пароль 2FA (автоудаление) |
| `имя <Имя> [Фамилия]` / `пропустить` | Указать имя или пропустить фото профиля при регистрации |
| `отмена` | Прервать текущий вход или отменить создание найденного контакта |
| `выход` | Завершить и сбросить текущую сессию MAX |
| `верификация` (`verify`) | Запустить интерактивную SAS-верификацию ключей |
| `чаты` | Список синхронизированных диалогов, групп и каналов |
| `создать <чат>` | Создать портальную комнату по номеру, диапазону или названию |
| `скрыть <чат>` | Убрать комнату только из Matrix (чат в MAX сохраняется) |
| `выйти <чат>` | Выйти из группы или канала в MAX |
| `удалить <чат>` + `подтвердить-удаление` | Удалить чат и историю в MAX (требует подтверждения) |
| `история <чат> [кол-во]` | Подгрузить историю сообщений в указанный портал |
| `ссылка <чат>` | Получить инвайт-ссылку для группы или канала |
| `онлайн <чат>` | Показать статус присутствия и время визита собеседника |
| `поиск <+7...>` | Найти пользователя MAX по номеру телефона |
| `диалог <ID \| @max_...>` | Открыть личный диалог по ID пользователя MAX или госта |
| `каналы [страница]` | Просмотреть рекомендованные каналы MAX |
| `найти <запрос \| страница>` | Поиск публичных каналов, групп и ботов |
| `вступить <номер \| ссылка>` | Подписаться на найденные каналы/группы или по ссылке |
| `создать-группу <название>` / `создать-канал <название>` | Создать новую группу или публичный канал в MAX |
| `синхронизация` | Повторно синхронизировать Space и порталы |

#### Быстрые команды внутри портальных комнат

| Команда | Описание |
|---|---|
| `!история [кол-во]` | Подгрузить историю в текущую комнату |
| `!онлайн` | Статус собеседника в текущем личном диалоге |
| `!ссылка` | Инвайт-ссылка для текущей группы или канала |
| `!скрыть` | Скрыть комнату из Matrix, не выходя из чата в MAX |
| `!выйти` | Выйти из текущей группы/канала в MAX |
| `!удалить` | Запросить удаление текущего чата в MAX |
| `очистить [кол-во]` / `очистить все` | Очистить историю сообщений в текущей комнате |

#### Команды администратора (`PermissionAdmin`)

| Команда | Описание |
|---|---|
| `помощь админ` | Справка по административным командам |
| `конфиг` / `конфиг <ключ> <значение>` / `конфиг перечитать` | Просмотр, горячее изменение или перечитывание `config.yaml` |
| `переподключить` | Принудительное переподключение шлюза MAX |
| `обновить-ключи` | Обновление доверия устройств, кросс-подписи и OTK |
| `обновить-аватары` | Принудительное обновление аватаров комнат |
| `очистить-все` / `удалить-все` | Мягкая очистка или полное удаление всех портальных комнат |

---

## Решение проблем и FAQ

- **Мост не запускается с ошибкой `invalid configuration: appservice.as_token ...`**:
  Выполните генерацию через `-g -c /data/config.yaml -r /data/registration.yaml` либо задайте реальные секреты в `config.yaml` / переменных окружения. Запуск с шаблонными токенами намеренно заблокирован.
- **Ошибка прав записи в `/data` внутри Docker**:
  Контейнер запускается от UID/GID `1000` (`mautrix`). Выдайте права на хосте: `chown -R 1000:1000 ./data`.
- **После входа не появились комнаты автоматически**:
  По умолчанию флаги `sync.create_dms`, `sync.create_groups`, `sync.create_channels` выключены (`false`). Используйте `чаты` и `создать <номер>` для выборочного создания комнат либо включите автосоздание в `config.yaml`.
- **Element X не расшифровывает сообщения (`no session with given ID found`)**:
  1. Проверьте, что в `registration.yaml` указаны `de.sorunome.msc2409.push_ephemeral: true`, `push_ephemeral: true` и `org.matrix.msc3202: true`.
  2. Выполните `верификация` в комнате управления для подтверждения устройства бота.
  3. При рассинхронизации ключей с Synapse выполните однократный запуск с флагом `-reset-e2ee`.
- **Подробные логи для отладки**:
  Задайте `LOG_LEVEL=debug` (или `logging.level: "debug"` в `config.yaml`). Для систем сбора логов доступен формат `logging.format: "json"`.

---

## Разработка и использование `pkg/maxgo`

### Структура проекта

```text
.
├── cmd/mautrix-max/      # Точка входа CLI (-g/-c/-r, flock, graceful shutdown)
├── pkg/maxgo/            # Переиспользуемая Go-библиотека бинарного протокола MAX
├── internal/
│   ├── bridge/           # Ядро Matrix AppService моста, E2EE, медиа, CDP, команды
│   ├── cache/            # Потокобезопасный ограниченный TTLCache[K, V]
│   ├── formatting/       # Конвертер UTF-16 разметки MAX -> Matrix HTML
│   └── logging/          # Единая настройка zerolog
└── docs/                 # Архитектура, протокол MAX, справочник опкодов, CDP-вход
```

### Использование `pkg/maxgo` как отдельной Go-библиотеки

```go
package main

import (
	"context"
	"log"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

func main() {
	client := maxgo.NewClient("", "")
	client.SetAuth("<ваш_токен_сессии>", 0)
	client.OnPacket(func(pkt *maxgo.Packet) {
		log.Printf("opcode=%d cmd=%d payload=%v", pkt.Opcode, pkt.Cmd, pkt.Payload)
	})

	if err := client.Connect(context.Background()); err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	if _, err := client.SendMessage(0, "Привет, Избранное"); err != nil {
		log.Fatal(err)
	}
}
```

### Запуск проверок и тестов

```bash
go vet ./...
go test -race -count=1 ./...
```

---

## Документация

- [Архитектура системы](docs/architecture.md) — компонентная схема, мульти-тенантность, схема БД, E2EE и кэширование.
- [Спецификация бинарного протокола MAX](docs/protocol.md) — формат 10-байтового заголовка, MsgPack Ext 1, LZ4, таблица опкодов.
- [Заметки по реверс-инжинирингу протокола MAX](docs/reverse-engineering.md) — подробный разбор потоков медиа, авторизации и краевых случаев.
- [Справочник опкодов](docs/opcodes/README.md) — детальные схемы payload по каждому опкоду (`docs/opcodes/opcode_*.md`).
- [Поток веб-авторизации и регистрации (CDP)](docs/cdp-auth.md) — прохождение капчи, SMS, 2FA и регистрации через Headless Chromium.

---

## Отказ от ответственности и лицензия

**Отказ от ответственности**: это независимый неофициальный open-source проект, не связанный с MAX или VK и не поддерживаемый ими. Используйте мост на свой риск с соблюдением правил целевой платформы.

Проект распространяется под лицензией **GNU Affero General Public License v3.0 (AGPL-3.0)**. Подробнее см. в файле [LICENSE](LICENSE).

<p align="center">
  <img src="docs/assets/logo.png" alt="mautrix-max logo" width="112" height="112" />
</p>

<h1 align="center">mautrix-max-patched</h1>

<p align="center">
  <b>English</b> | <a href="README.ru.md">Русский</a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.25+">
  <img src="https://img.shields.io/badge/Matrix-AppService%20%7C%20MSC2409%20%7C%20MSC3202-000000?logo=matrix" alt="Matrix E2EE">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue.svg" alt="License: AGPL-3.0"></a>
</p>

**An independent fork of [mautrix-max](https://github.com/papaklim/mautrix-max) for multi-user Matrix homeservers.** Maintained by [@nikolya-prodigy](https://github.com/nikolya-prodigy).

Thank you to [@papaklim](https://github.com/papaklim) for building the original bridge, documenting the MAX protocol and developing [maxgo](https://github.com/papaklim/mautrix-max/tree/main/pkg/maxgo). This fork builds on that work to give each user control over which chats and participants appear in Matrix.

Includes upstream changes through [`19d41dd`](https://github.com/papaklim/mautrix-max/commit/19d41dda5482ff14b2474adbec2372ed7e4c6fd1). Modified on 27 December 2026.

[Changelog](CHANGELOG.md) · [Upstream sync guide (Russian)](docs/upstream-sync.ru.md) · [AGPL-3.0 license](LICENSE)

## Fork features

You can sign in without importing your chat list into Matrix rooms. Let the first incoming direct message open a room automatically, then list groups and channels with `Чаты`. Send `Создать 5` to open chat number 5.

| Goal | How it works |
|---|---|
| Choose which rooms to open | Enable `sync.manual_portals` and optionally `sync.auto_create_dms_on_message` for incoming DMs. |
| Keep address books separate | `sync.isolate_contacts` keeps names and photos separate for each login. |
| Limit account creation | [Individual senders](#encrypted-ghost-senders) appear as people post. With a limit of 20, the bot alerts you when slot 20 fills and labels messages from additional authors. |
| Check shared accounts | [max-cleanup](#reviewing-unused-max-ghosts) checks references across logins before deactivating a single account. |
| Use [MAX bot buttons](#max-bot-buttons) | Tap a numbered reaction or reply to a menu with `!Кнопка 2`. |

See the [configuration reference](#configuration-reference) for the opt-in settings and prerequisites.

## Bridge overview

A multi-user **Matrix <-> MAX** puppeting bridge written in Go, built on top of [mautrix-go](https://github.com/mautrix/go) and a custom native binary WebSocket client (`pkg/maxgo`) for the [MAX](https://max.ru) messenger.

It bridges direct messages, group chats, channels, Saved Messages, rich media, reactions, polls, typing indicators, presence, and pinned messages with native **Matrix End-to-End Encryption (Megolm/Olm)** and interactive **SAS device verification** for Element / Element X.

---

## Table of Contents

- [How It Works](#how-it-works)
- [Screenshots](#screenshots)
- [Feature Matrix & Limitations](#feature-matrix--limitations)
- [Requirements](#requirements)
- [Quick Start (Docker Compose)](#quick-start-docker-compose)
- [Building from Source](#building-from-source)
- [Configuration Reference](#configuration-reference)
- [User Guide & Bot Commands](#user-guide--bot-commands)
- [Troubleshooting & FAQ](#troubleshooting--faq)
- [Development & Using `pkg/maxgo`](#development--using-pkgmaxgo)
- [Documentation](#documentation)
- [Disclaimer & License](#disclaimer--license)

---

## How It Works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-light.svg">
    <img alt="mautrix-max Architecture" src="docs/assets/architecture-light.svg" width="100%">
  </picture>
</p>

- **Direct binary protocol (`pkg/maxgo`)**: connects directly to `wss://api.oneme.ru/websocket` using MAX's 10-byte framed MsgPack + LZ4 wire protocol (no official Bot API required).
- **Multi-tenant isolation**: each Matrix user gets an isolated MAX WebSocket session, private control room, personal Matrix Space, and isolated portal rooms `(chat_id, receiver_mxid)`.
- **On-demand Chromium auth**: Headless Chromium (via `chromedp`) is launched only during login or registration to handle VK ID captcha, SMS codes, and 2FA cloud passwords cleanly per user.

---

## Screenshots

<table>
  <tr>
    <td align="center" width="50%">
      <img src="docs/assets/screenshot-space.jpg" alt="Dedicated MAX Space and badged rooms in Element X" width="320" /><br />
      <sub>Dedicated Matrix Space with MAX-badged chats, channels, and Saved Messages in Element X</sub>
    </td>
    <td align="center" width="50%">
      <img src="docs/assets/screenshot-bot.jpg" alt="Verified E2EE MAX Bot management room" width="320" /><br />
      <sub>Verified E2EE control room (<code>MAX Бот</code>) with interactive commands</sub>
    </td>
  </tr>
</table>

---

## Feature Matrix & Limitations

| Feature | MAX -> Matrix | Matrix -> MAX | Notes |
|---|:---:|:---:|---|
| Direct messages, groups, channels, Saved Messages | Yes | Yes | Dedicated Matrix Space per user |
| Text formatting (bold, italic, underline, strike, code, links) | Yes | Yes | UTF-16 offset conversion for MAX markup |
| Replies & quotes | Yes | Yes | Mapped via `message_mappings` |
| Forwarded messages | Yes | Limited | Resolves original sender / channel name |
| Edits (`m.replace`) | Yes | Yes | Content-diff deduplication |
| Deletions / redactions | Yes | Yes | Optional `preserve_deleted_messages` mode |
| Photos & media albums | Yes | Yes | Auto JPEG conversion and EXIF stripping |
| Videos | Yes | Yes | Server-side poster & duration via `ffmpeg` |
| Documents & arbitrary files | Yes | Yes | Size limits configurable |
| Voice notes (MSC3245) | Yes | Yes | Audio waveform extraction included |
| Stickers & locations | Yes | Limited | Rendered cleanly in Matrix clients |
| Reactions (`m.reaction`) | Yes | Yes | Add, replace, and remove |
| Native polls (MSC3381) | Yes | Yes | Live vote updates via `active_polls` |
| Pinned messages | Yes | Yes | Synced with room `m.room.pinned_events` |
| Typing (`m.typing`) & presence (`m.presence`) | Yes | Yes | Online status and last seen tracking |
| Room avatars with MAX badge | Yes | — | SHA-256 deduplication across rotating `?r=` CDN URLs |
| End-to-End Encryption (Megolm/Olm) | Yes | Yes | MSC2409/MSC3202, SAS verification, cross-signing |
| Contact & public channel discovery | Yes | — | Search by phone number or keyword |
| Voice / video calls | No | No | The bridge reports calls as messages. Answer in MAX |
| Double-puppeting | No | No | Standard bot + ghost puppet model |

> [!NOTE]
> Bot commands and system notices are currently in **Russian** (matching the primary MAX user base).

---

## Requirements

- **Matrix Homeserver**: Synapse (tested with v1.111+ / Authenticated Media MSC3916) with AppService support for `de.sorunome.msc2409.push_ephemeral` and `org.matrix.msc3202`.
- **Database**: PostgreSQL 15+ (recommended) or SQLite3.
- **Runtime (Docker)**: ~150 MB RAM idle; ~400–600 MB RAM peak while Headless Chromium is active during login.
- **Building from source**: Go 1.25+, CGO (`gcc`/`g++`), `libolm-dev`, `ffmpeg`, and `chromium` (for web login).

---

## Quick Start (Docker Compose)

### 1. Build the fork

Build from a clean checkout of the fork. The bot uses the commit hash to link to its source in the help message.

```bash
git clone --branch patch/manual-portals https://github.com/nikolya-prodigy/mautrix-max-patched.git
cd mautrix-max-patched
docker build --build-arg SOURCE_REVISION="$(git rev-parse HEAD)" -t localhost/mautrix-max-patched:local .
```

For Ansible deployments, pin the full commit hash and build from `git archive <commit>`. Git embeds the revision for the source link. The Ansible role is maintained separately.

Without a revision the bot links to the working branch. If you modify the code, make your version available and update the [source link](internal/bridge/source.go).

### 2. Configure & Generate `registration.yaml`

Create a data directory, download or copy [config.example.yaml](config.example.yaml), and adjust `homeserver.address`, `homeserver.domain`, `bridge.database`, and `bridge.permissions`:

```bash
mkdir -p data
cp config.example.yaml data/config.yaml
# Edit data/config.yaml
```

Replace `change_me` in the database URL and the [Compose example](docker-compose.example.yml) with the same password. Check both service addresses. The example hostnames require Synapse and the bridge to share a Docker network.

> [!IMPORTANT]
> The container runs as non-root user `mautrix` (UID/GID `1000`). Ensure your host `./data` directory is writable by UID `1000` (`chown -R 1000:1000 ./data`).

Generate the Synapse Application Service registration file (missing `as_token`, `hs_token`, and `bridge.encryption.passphrase` are generated automatically with `crypto/rand` and written back into `data/config.yaml`):

```bash
docker run --rm -v "$(pwd)/data:/data" localhost/mautrix-max-patched:local \
  -g -c /data/config.yaml -r /data/registration.yaml
```

### 3. Register the AppService in Synapse

Copy `data/registration.yaml` into your Synapse configuration directory (see [registration.example.yaml](registration.example.yaml) for the exact format) and add it to `homeserver.yaml`:

```yaml
app_service_config_files:
  - "/path/to/registration.yaml"
```

Restart Synapse so it loads the new registration.

### 4. Start the Bridge

Use [docker-compose.example.yml](docker-compose.example.yml) as a starting point:

```bash
cp docker-compose.example.yml docker-compose.yml
docker compose up -d
docker compose ps mautrix-max
```

---

## Building from Source

```bash
# Debian / Ubuntu dependencies
sudo apt-get install -y libolm-dev gcc g++ ffmpeg chromium

# macOS dependencies
brew install olm ffmpeg

# Build binary (on macOS, pass CGO flags pointing to Homebrew libolm)
CGO_ENABLED=1 go build -ldflags="-X github.com/papaklim/mautrix-max/internal/bridge.sourceRevision=$(git rev-parse HEAD)" -o mautrix-max ./cmd/mautrix-max

# Generate registration and run
./mautrix-max -g -c config.yaml -r registration.yaml
./mautrix-max -c config.yaml
```

---

## Configuration Reference

Full template: [config.example.yaml](config.example.yaml).

### Key `config.yaml` Sections

| Section / Key | Required | Description |
|---|:---:|---|
| `homeserver.address` | Yes | Internal or public URL of Synapse (e.g. `http://matrix-synapse:8008`) |
| `homeserver.domain` | Yes | Matrix server name (e.g. `example.com`) |
| `homeserver.admin_token` | No | Optional Synapse Admin token for admin room/media purge commands |
| `appservice.address` | Yes | Address where Synapse reaches the bridge (e.g. `http://mautrix-max:29318`) |
| `appservice.as_token` / `hs_token` | Yes | AppService tokens matching `registration.yaml` (fail-fast validated on startup) |
| `appservice.bot_local` / `bot_device_id` | No | Bridge bot localpart (default `maxbot`) and E2EE device ID (`MAX_BRIDGE_BOT`) |
| `bridge.database` | Yes | PostgreSQL URI or `sqlite:/data/mautrix-max.db` |
| `bridge.permissions` | Yes | Access map by MXID, domain, or `*`: `admin`, `user`, `relay`, `deny` |
| `bridge.encryption.allow` / `default` | No | Enable E2EE support (`allow`) and encrypt new portals by default (`default`) |
| `bridge.encryption.passphrase` | If E2EE | Passphrase for the Megolm crypto store (or set via `CRYPTO_PASSPHRASE`) |
| `bridge.encryption.min_trust_level` | No | Minimum trust level: `unverified`, `cross-signed-untrusted`, `cross-signed-tofu`, `cross-signed-verified`, `verified` |
| `bridge.encryption.allow_key_sharing` | No | Respond to `m.room_key_request` from other devices (default `false`) |
| `bridge.encryption.signed_sender_owner` | No | Matrix ID of the portal owner. Requires `sync.encrypted_ghosts`, mandatory encryption and disabled key requests. |
| `bridge.encryption.signed_sender_dms` | No | Use signed sender devices for this owner's linked DMs. |
| `bridge.encryption.signed_sender_groups` | No | Use signed devices for approved authors in this owner's linked groups. No roster import. Extra authors are relayed by the bot with attribution. Turning this off keeps existing device keys. |
| `bridge.encryption.signed_sender_room` | No | A single DM room ID for testing. Mutually exclusive with the two switches above. |
| `bridge.encryption.require` | No | Require Megolm for relayed Matrix messages and notices. Set `allow` and `default` to true and disable key sharing. Default false. |
| `bridge.avatar_badge` | No | Overlay MAX badge on bridged room avatars (default `true`) |
| `bridge.preserve_deleted_messages` | No | Strike through deleted MAX messages instead of redacting them in Matrix |
| `logging.level` / `logging.format` | No | `debug`, `info`, `warn`, `error` and `console` or `json` |
| `sync.manual_portals` | No | Require explicit portal creation. Overrides `create_*` and implies `lazy_ghosts`. Defaults to `false`. |
| `sync.catchup_limit` | No | Check the latest 1–500 messages per linked room for gaps on login or reconnect. Disabled by default (0). Requires `manual_portals` and `bridge.encryption.require`. The first run starts at the current time. Use `Статус` for the result. If the bot reports a truncated check, request older messages with `!история 100` in the affected room. |
| `sync.outbox_ttl_seconds` | No | Seconds to keep unsent operations (1–86400). Zero keeps the legacy in-memory queue. Requires `manual_portals`, `bridge.encryption.require` and a crypto passphrase. Restart the bridge after changing this setting. |
| `sync.auto_create_dms_on_message` | No | Open DMs on incoming messages. Requires `manual_portals: true`. Defaults to `false`. |
| `sync.isolate_contacts` | No | Keep address books and searches per login. Shared Matrix ghosts use neutral names. Requires manual portals. Default `false`. |
| `sync.encrypted_ghosts` | No | Send as the contact’s Matrix account using the bridge device for encryption by default. |
| `sync.group_sender_limit` | No | Optional quota of distinct sender ghosts per login and group. Reservations persist across reopening. Additional authors use labeled bot messages. Set 0 for bot only. Requires manual portals. |
| `sync.track_ghost_usage` | No | Record contact, owner and room IDs for optional cleanup checks. Defaults to `false`. |
| `sync.lazy_ghosts` | No | Skip bulk registration of contacts and group members. Background reactions and read receipts only reuse active ghosts. Defaults to `false`. |
| `sync.create_dms` / `create_groups` / `create_channels` | No | Auto-create Matrix portals on login or create them selectively via `создать` |
| `sync.limit` / `initial_history_count` | No | Max chats fetched during sync and initial backfill message count |

With `bridge.encryption.require`, use a private encrypted room with the bot. With `sync.encrypted_ghosts` disabled, the bot labels group messages without using the sender quota. Plain messages and stickers from Matrix are ignored. Failed encryption or unexpected recipients block delivery without a plaintext retry. Attachments are encrypted before upload and separate video thumbnails are omitted. Room names, avatars and membership remain Matrix state. This protects the Matrix leg only. Device trust still follows `min_trust_level`. Test with Go 1.25 as in the Dockerfile. A two-client test with Go 1.27 and mautrix-go 0.29.0 failed to deliver session keys.

The persistent outbox encrypts text, replies, edits, reactions and locations until a send attempt begins. Photos, files and voice require a live connection. The bridge clears the payload before sending and keeps the outcome for about a day. Missing acknowledgements trigger a warning without an automatic retry.

Use `!доставка` in a portal or reply with it to a specific outgoing message. Confirmation indicates MAX accepted the operation. It does not imply the recipient read it.

### CLI Flags & Environment Variables

| CLI Flag | Env Variable | Description |
|---|---|---|
| `-c`, `-config <path>` | — | Path to `config.yaml` (default `config.yaml`) |
| `-g`, `-generate-registration` | — | Generate `registration.yaml` (and fill missing tokens in `config.yaml`), then exit |
| `-r`, `-registration <path>` | — | Output path for `-g` (default `registration.yaml`) |
| `-homeserver <url>` | `HOMESERVER_URL` | Override `homeserver.address` |
| — | `HOMESERVER_DOMAIN` | Override `homeserver.domain` |
| `-appservice <url>` | `APPSERVICE_URL` | Override `appservice.address` |
| `-port <port>` | — | HTTP listen port for Synapse transactions (default `29318`) |
| `-reset-e2ee` | — | Delete bot device on Synapse and reset local E2EE DB |
| — | `APPSERVICE_AS_TOKEN` / `APPSERVICE_HS_TOKEN` | Override AppService tokens |
| — | `DATABASE_URL` | Override `bridge.database` |
| — | `CRYPTO_PASSPHRASE` | Override `bridge.encryption.passphrase` |
| — | `SYNAPSE_ADMIN_TOKEN` | Override `homeserver.admin_token` |
| — | `LOG_LEVEL` | Override `logging.level` (`debug`, `info`, `warn`, `error`) |

---

## User Guide & Bot Commands

### 1. Logging In & Verifying E2EE

1. Start a direct chat with `@maxbot:<your-domain>` in Element / Element X.
2. Send `вход +79991234567` (or `регистрация +79991234567` for a new account).
3. The bridge launches an isolated Headless Chromium session, handles VK ID captcha automatically, and posts step-by-step screenshots in the encrypted chat if needed.
4. Send `код 123456` when the SMS/MAX code arrives (the bridge automatically redacts your message after 1 second).
5. If cloud 2FA is enabled, send `пароль <your_password>` (also redacted automatically).
6. After login, accept the **SAS verification** request from `@maxbot` (or trigger it manually with `верификация`) so Element X marks the bridge device as verified and automatically rotates outbound Megolm sessions.

### 2. Working with Chats & Portals

When `sync.create_groups` and `sync.create_channels` are off, messages in unlinked groups and channels do not create rooms. Reactions never open rooms. Leaving a portal in Matrix preserves the conversation in MAX. For manual selection, set `sync.manual_portals: true` and send `чаты` to list your chats.

Manual mode keeps chat metadata for the list and skips messages, reactions and history for unlinked chats, including Saved Messages. Existing links remain active. Explicit commands to open a DM, join a group or subscribe to a channel can also link rooms.

- `создать 1` — bridge chat #1 from the list
- `создать 1, 3, 5` — bridge multiple chats
- `создать 1-4` — bridge a range of chats
- `создать работа` — bridge by partial title match
- `скрыть 1` — disconnect the Matrix room and keep the conversation in MAX

Live messages and backfilled history in linked rooms can register a Matrix account for each sender. Use `sync.group_sender_limit` to cap group sender registrations. Leaving a Matrix portal in manual mode hides it locally. To leave a group in MAX use `выйти`. Inviting or kicking ghosts via Matrix does not change MAX group membership in manual mode. Existing accounts are retained. With `lazy_ghosts`, some reactions and receipts may be missing until their senders become active again after a restart.

To open incoming DMs automatically while keeping groups and channels manual, use these settings.

```yaml
sync:
  manual_portals: true
  auto_create_dms_on_message: true
```

Only a live message from the other participant can open a DM. Login, history, reactions and outgoing messages do not trigger creation. Hidden DMs stay hidden until manually reopened. Ambiguous dialogs, known bots and Saved Messages require explicit selection.

#### Encrypted ghost senders

Enable `sync.encrypted_ghosts` with `bridge.encryption.require`, `sync.manual_portals`, `sync.isolate_contacts`, `sync.track_ghost_usage` and an explicit `sync.group_sender_limit`. Only linked DMs get a ghost on sync. Group senders join with their room-specific name and available MAX photo. After connecting, the bridge checks up to 20 previously reserved group senders per login for missing photos, without inviting anyone. Other authors are checked when they next send a message. Photos and names are room state visible to the homeserver. Clients may warn that a ghost message was encrypted by the bot device.

Only new group messages reserve sender slots. The bot alerts the owner when the last slot is taken and labels overflow messages. In the control room use `Чаты` to find the group number, then `Лимит 5` for current usage, `Лимит 5 30` for 30 slots, `Лимит 5 все` for unlimited active authors, `Лимит 5 0` for bot only or `Лимит 5 сброс` for the YAML default. These commands do not import rosters or delete accounts.

#### MAX bot buttons

In a linked bot DM, tap a numbered reaction below a new menu, or reply to that message with `!Кнопка 2`. The bridge adds reactions for the first ten actions. Use replies for larger numbers. Tapping submits the action immediately. Removing a reaction does not undo it.

The bridge supports `CALLBACK` buttons and web links. Use MAX for forwarded menus, mini apps and requests for contact or location data. Callback details stay in memory for up to 24 hours. Request a fresh menu after a restart or expiry. Check MAX before retrying an unconfirmed action.

#### Call notifications

This branch includes an [opt-in DM decline command and a local audio experiment (Russian)](docs/calls.ru.md). The command is disabled by default. Calls still require MAX.

Calls in linked chats are reported in their rooms. In manual mode, incoming or missed calls from unlinked DMs go to the existing control room. No room or ghost is created. Hidden chats and unlinked groups remain silent. Answer in MAX. Notifications depend on the events MAX sends to its web client and on your Matrix notification preferences.

### 3. Command Reference

Command verbs are case-insensitive (e.g., `Чаты`, `чаты`, and `ЧАТЫ` all work), while argument case (passwords, names, invite links) is preserved.

#### Control Room Commands (DM with `@maxbot`)

| Command | Description |
|---|---|
| `помощь` | Show help and command overview |
| `статус` | Show MAX WebSocket, confirmed login, portal count, and E2EE status |
| `восстановить` | In your control room, sign in with the saved phone number after MAX rejects a session. Existing room bindings require the same MAX account. Temporary network failures retry automatically. |
| `вход <phone>` / `регистрация <phone>` | Start browser login or registration |
| `код <code>` / `пароль <pwd>` | Submit SMS code or 2FA cloud password (auto-redacted) |
| `имя <First> [Last]` / `пропустить` | Set profile name or skip avatar step during registration |
| `отмена` | Cancel active login or pending contact creation |
| `выход` | Log out and clear the MAX session |
| `верификация` (`verify`) | Start interactive SAS key verification |
| `чаты` | List synchronized MAX dialogs, groups, and channels |
| `создать <target>` | Create portal room(s) by index, range, or name |
| `скрыть <target>` | Remove Matrix portal only (chat remains in MAX) |
| `выйти <target>` | Leave a group or channel in MAX |
| `удалить <target>` + `подтвердить-удаление` | Delete a chat and its history in MAX (requires confirmation) |
| `история <target> [count]` | Backfill message history into a portal |
| `ссылка <target>` | Fetch invite link for a group or channel |
| `онлайн <target>` | Show contact online status and last seen time |
| `поиск <+7...>` | Find a MAX user by phone number |
| `диалог <id \| @max_...>` | Open a 1:1 dialog by MAX user ID or ghost MXID |
| `каналы [page]` | Browse recommended MAX channels |
| `найти <query \| page>` | Search public channels, groups, and bots |
| `вступить <index \| link>` | Join channel(s)/group(s) from search results or invite link |
| `создать-группу <title>` / `создать-канал <title>` | Create a new group chat or public channel in MAX |
| `синхронизация` | Re-sync Space and portal memberships |

#### In-Portal Shortcut Commands (inside any bridged room)

| Command | Description |
|---|---|
| `!история [count]` | Backfill history in the current room |
| `!онлайн` | Show online status of the 1:1 dialog partner |
| `!ссылка` | Get invite link for the current group/channel |
| `!скрыть` | Hide/remove the Matrix room without leaving MAX |
| `!выйти` | Leave the group/channel in MAX |
| `!удалить` | Request deletion of the chat in MAX |
| `очистить [count]` / `очистить все` | Clear message history in the current room |

#### Admin Commands (`PermissionAdmin`)

| Command | Description |
|---|---|
| `помощь админ` | Show administrator commands |
| `конфиг` / `конфиг <key> <value>` / `конфиг перечитать` | Inspect, hot-update, or reload `config.yaml` |
| `переподключить` | Force reconnect of the MAX gateway |
| `обновить-ключи` | Re-trust devices, upload cross-signing keys, and share OTKs |
| `обновить-аватары` | Force-refresh badged room avatars |
| `очистить-все` / `удалить-все` | Soft-clear or purge all portal rooms. Manual mode disables `удалить-все`, Synapse admin operations and direct writes to the homeserver database. Direct invites use Matrix `is_direct`. |

---

## Reviewing unused MAX ghosts

This branch includes a standalone PostgreSQL and Synapse tool, `max-cleanup`. Enable `sync.track_ghost_usage: true` **before the first login**. The `max_ghost_refs` table retains associations between MAX IDs, Matrix users and rooms after a group is hidden. It cannot reconstruct missing references from periods when tracking was off.

Hiding a group never deactivates accounts automatically. Only a ghost tracked in one explicitly hidden group can qualify. Known contacts and DMs across all logins, including unlinked dialogs, other portal references and Matrix memberships protect accounts. An active link to the same MAX group under a different login protects the whole group. Missing contact snapshots, unknown dialog owners or API errors can prevent cleanup. The bridge can only check data it has received.

Pass the dedicated **bridge** PostgreSQL connection URI in `DATABASE_URL` and an admin token in `SYNAPSE_ADMIN_TOKEN` to the utility alone. Build from this branch, use HTTPS or a loopback tunnel and preview first.

```bash
go build -o max-cleanup-bin ./cmd/max-cleanup
./max-cleanup-bin -server https://matrix.example.org -domain example.org
```

For a single deactivation, stop the bridge, close other clients of its database and rerun with the exact pair from the preview, e.g. `-deactivate '@max_42:example.org' -room '!group:example.org'`. The utility repeats all checks. The Docker image includes `/app/max-cleanup`. The default `-appservice` is `max`.

**Consequences.** [Synapse deactivation](https://element-hq.github.io/synapse/latest/admin_api/user_admin_api.html#deactivate-account) removes sessions, keys and room memberships. Existing messages, media and account records remain. Future bridging for the same sender may require administrator intervention. Keep the ghost active if you expect future messages.

## Troubleshooting & FAQ

- **Startup fails with `invalid configuration: appservice.as_token ...`**:
  Run the bridge with `-g -c /data/config.yaml -r /data/registration.yaml` or set real secrets in `config.yaml` / env vars. Placeholder secrets are intentionally rejected at startup.
- **Permission denied writing to `/data` in Docker**:
  The container runs as UID/GID `1000` (`mautrix`). Fix ownership on the host: `chown -R 1000:1000 ./data`.
- **No rooms appear automatically after login**:
  By default `sync.create_dms`, `sync.create_groups`, and `sync.create_channels` are `false`. Run `чаты` and `создать <number>` to bridge selected chats, or enable auto-creation in `config.yaml`.
- **Element X cannot decrypt messages (`no session with given ID found`)**:
  1. Ensure `de.sorunome.msc2409.push_ephemeral: true`, `push_ephemeral: true`, and `org.matrix.msc3202: true` are present in `registration.yaml`.
  2. Run `верификация` in the control room to verify the bot device.
  3. If the bot's crypto store was wiped or desynced from Synapse, restart once with `-reset-e2ee`.
- **Enable verbose diagnostics**:
  Set `LOG_LEVEL=debug` (or `logging.level: "debug"` in `config.yaml`) and optionally `logging.format: "json"` for log aggregators.

---

## Development & Using `pkg/maxgo`

### Project Layout

```text
.
├── cmd/mautrix-max/      # CLI entrypoint (-g/-c/-r, flock, graceful shutdown)
├── pkg/maxgo/            # Reusable MAX binary WebSocket client library
├── internal/
│   ├── bridge/           # Matrix AppService bridge core, E2EE, media, CDP, commands
│   ├── cache/            # Bounded thread-safe TTLCache[K, V]
│   ├── formatting/       # MAX UTF-16 markup -> Matrix HTML formatter
│   └── logging/          # Unified zerolog setup
└── docs/                 # Architecture, MAX protocol, opcode reference, CDP auth flow
```

### Using `pkg/maxgo` as a Go Library

```go
package main

import (
	"context"
	"log"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

func main() {
	client := maxgo.NewClient("", "")
	client.SetAuth("<your_session_token>", 0)
	client.OnPacket(func(pkt *maxgo.Packet) {
		log.Printf("opcode=%d cmd=%d payload=%v", pkt.Opcode, pkt.Cmd, pkt.Payload)
	})

	if err := client.Connect(context.Background()); err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	if _, err := client.SendMessage(0, "Hello Saved Messages"); err != nil {
		log.Fatal(err)
	}
}
```

### Running Tests

```bash
go vet ./...
go test -race -count=1 ./...
```

---

## Documentation

- [MAX backup checks and Proxmox recovery (Russian)](docs/recovery-proxmox.ru.md)
- [System Architecture](docs/architecture.md) — component diagram, multi-tenancy, database schema, E2EE & caching design.
- [MAX Binary Protocol Specification](docs/protocol.md) — framing layout, MsgPack Ext 1, LZ4 compression, opcode overview.
- [MAX Protocol Reverse Engineering Notes](docs/reverse-engineering.md) — detailed protocol findings, media flows, edge cases.
- [Opcode Reference](docs/opcodes/README.md) — per-opcode payload schemas (`docs/opcodes/opcode_*.md`).
- [CDP Web Auth & Registration Flow](docs/cdp-auth.md) — Headless Chromium captcha, SMS, 2FA, and registration flow.

---

## Disclaimer & License

**Disclaimer**: This is an independent, unofficial open-source project and is not affiliated with, endorsed by, or connected to MAX or VK. Use at your own risk and in compliance with the target platform's terms of service.

Licensed under the **GNU Affero General Public License v3.0 (AGPL-3.0)**. See [LICENSE](LICENSE) for details.

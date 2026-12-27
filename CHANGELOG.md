# mautrix-max-patched

Changes maintained by [@nikolya-prodigy](https://github.com/nikolya-prodigy) on top of [@papaklim’s original bridge](https://github.com/papaklim/mautrix-max). Dates below refer to the fork. Some fixes are now shared with upstream.

[Русский](#история-изменений) · [English](#changes)

## История изменений

### 27 декабря 2026

- Обновлены инструкции сборки форка. В приветствии и справке бота появилась ссылка на исходники. При сборке с указанием коммита ссылка открывает именно эту версию.
- [Объединены изменения](https://github.com/nikolya-prodigy/mautrix-max-patched/commit/2ed7898) из оригинала по [19d41dd](https://github.com/papaklim/mautrix-max/commit/19d41dd). Мост умеет извлекать кадр из видео и рассчитывать форму звуковой волны. Реакции не открывают комнаты, а выход из комнаты Matrix сохраняет чат в MAX.

### 26 декабря 2026

- Добавлены отдельные отправители в зашифрованных комнатах и лимиты активных авторов для каждой группы. При достижении лимита владелец получает уведомление.
- Кнопки ботов MAX можно нажимать реакцией или ответом на меню. Уведомления о входящих звонках из личных чатов приходят даже без открытой комнаты.

### 23 декабря 2026

- Команды принимаются в любом регистре. Список чатов запрашивает недостающие имена собеседников по мере необходимости.

### 20 декабря 2026

- Добавлены ручной выбор чатов, автоматическое открытие входящих личных диалогов и создание виртуальных пользователей по мере активности.
- Разделены адресные книги пользователей. Добавлена утилита `max-cleanup` для проверки связей и деактивации отдельных аккаунтов.
- Добавлены отправка голосовых сообщений в MAX, обязательное шифрование по настройке и шифрование вложений.

## Changes

### 2026-12-27

- Updated fork build instructions. The bot now links to the source from its welcome and help messages. Builds with a revision link to that exact commit.
- [Merged upstream](https://github.com/nikolya-prodigy/mautrix-max-patched/commit/2ed7898) through [19d41dd](https://github.com/papaklim/mautrix-max/commit/19d41dd). Added video preview extraction and voice waveform generation. Reactions no longer open rooms. Leaving a Matrix room preserves the MAX chat.

### 2026-12-26

- Added individual senders in encrypted rooms, per-group quotas for active authors and a notification when the quota fills.
- Added numbered reactions and replies for MAX bot menus. Incoming call notices can reach the owner without opening a DM room.

### 2026-12-23

- Made commands case-insensitive and added on-demand name lookups for the chat list.

### 2026-12-20

- Added manual chat selection, automatic room creation for incoming DMs and on-demand ghost registration.
- Separated contact lists by login and added `max-cleanup` to check shared references before deactivating an individual ghost.
- Added outgoing MAX voice notes, optional enforcement of Matrix encryption and encrypted attachments.

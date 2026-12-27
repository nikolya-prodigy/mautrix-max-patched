# Opcode 82 — Request Video / Voice Upload URL (Запрос URL загрузки видео / голосовых)

## Статус проверки
**Проверено для голосовых сообщений (type=2, uploaderType=1)** / **Исследуется для видео**

---

## Описание
Запрашивает у сервера MAX одноразовый URL для выгрузки видеофайлов или голосовых сообщений (`AUDIO`).

---

## Формат запроса

### Видео
- **Cmd**: `0`
- **Opcode**: `82`
- **Payload**:
  - `count`: `int` (1)
  - `fileSize`: `int64` (размер видео в байтах)

```json
{
  "cmd": 0,
  "seq": 30,
  "opcode": 82,
  "payload": {
    "count": 1,
    "fileSize": 10485760
  }
}
```

### Голосовые сообщения (Ogg Opus)
Для голосовых сообщений нельзя использовать `fileId` из `Opcode 87`. Необходим отдельный аудио-слот:
- `count`: `1`
- `type`: `2`
- `uploaderType`: `1`

Загрузка выполняется `POST` на полученный `url` сырым потоком Ogg Opus (`48 kHz`, mono) с заголовками:
- `Content-Type: application/octet-stream`
- `Content-Disposition: attachment; filename=voice.ogg`
- `Content-Range: bytes 0-<len-1>/<len>`

Сервер может вернуть ошибку валидации с HTTP `200` (например `{"error_code":"1","error_data":"AUDIO_VALIDATION_FAILED"}`). В сообщении (`Opcode 64`) вложение имеет `_type: "AUDIO"`, `audioId`, `token`, `duration` (минимум `1000` мс) и `wave` (`80` байт, амплитуды `0..127`). При ошибке `*.not.ready` ожидание готовности выполняется по `Opcode 136` (`audioId`).

---

## Формат ответа
- **Cmd**: `1`
- **Opcode**: `82`
- **Payload**:
  - `info`: массив объектов с `url`, `token`, `videoId` (для голосовых используется как `audioId`).

---

## Заметки
Перед выгрузкой видео рекомендуется отправлять Opcode 65 (`type: "VIDEO"`).

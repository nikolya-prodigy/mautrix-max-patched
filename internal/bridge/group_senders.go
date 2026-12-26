package bridge

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"strconv"
	"strings"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Reserve a sender before registration. Reservations survive hiding, reopening
// and restarts. A failed reservation can only switch delivery to the bot.
func (u *User) reserveGroupSender(ctx context.Context, cid, uid int64, room id.RoomID) bool {
	allowed, _ := u.claimGroupSender(ctx, cid, uid, room)
	return allowed
}

// Only the transaction taking the final slot returns a positive threshold.
// The durable reservation prevents repeat notices even after a restart.
func (u *User) claimGroupSender(ctx context.Context, cid, uid int64, room id.RoomID) (bool, int) {
	limit := AppConfig.Sync.GroupSenderLimit
	if limit == nil {
		return true, 0
	}
	if u == nil || u.DB == nil || uid <= 0 || cid >= 0 || room == "" {
		return false, 0
	}
	u.mu.RLock()
	viewer := u.MaxViewerID
	u.mu.RUnlock()
	tx, err := u.DB.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0
	}
	defer tx.Rollback()
	// The portal is the serialization point for all writers to this quota.
	q := `SELECT 1 FROM portals WHERE receiver_mxid=$1 AND chat_id=$2 AND room_id=$3 AND NOT ignored`
	if u.DB.dialect == "postgres" {
		q += " FOR UPDATE"
	}
	var ok int
	if err = tx.QueryRowContext(ctx, q, u.MXID, cid, room).Scan(&ok); err != nil {
		return false, 0
	}
	nLimit := *limit
	if AppConfig.Sync.EncryptedGhosts {
		nLimit, err = groupLimit(ctx, tx, u.MXID, viewer, cid, *limit)
	}
	if err != nil || nLimit == 0 {
		return false, 0
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM max_group_senders WHERE receiver_mxid=$1 AND chat_id=$2 AND user_id=$3)`, u.MXID, cid, uid).Scan(&exists)
	if err != nil {
		return false, 0
	}
	if exists {
		return true, 0
	}
	var used int
	if nLimit > 0 {
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM max_group_senders WHERE receiver_mxid=$1 AND chat_id=$2`, u.MXID, cid).Scan(&used)
		if err != nil || used >= nLimit {
			return false, 0
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO max_group_senders(receiver_mxid,chat_id,user_id) VALUES ($1,$2,$3)`, u.MXID, cid, uid)
	if err != nil || tx.Commit() != nil {
		return false, 0
	}
	if used+1 == nLimit {
		return true, nLimit
	}
	return true, 0
}

func (u *User) notifySenderLimit(ctx context.Context, cid int64, limit int) {
	room := u.GetControlRoom()
	if room == "" {
		return
	}
	title := u.GetPortalTitle(cid)
	if title == "" {
		title = fmt.Sprintf("Группа %d", -cid)
	}
	body := fmt.Sprintf("В группе «%s» достигнут лимит авторов (%d). Сообщения остальных участников будут приходить от бота с подписью.\nОткройте «Чаты» и подставьте номер группы вместо N.\nЛимит N %d — увеличить лимит\nЛимит N все — снять ограничение для новых авторов", title, limit, int64(limit)+10)
	sendE2EEEvent(ctx, room, event.MessageEventContent{MsgType: event.MsgText, Body: body})
}

type relayAuthorKey struct{}

func relayAuthor(ctx context.Context, u *User, uid int64, self bool) context.Context {
	label := fmt.Sprintf("MAX %d", uid)
	if self {
		label = "Вы"
	} else if info := u.privateContact(uid); info.name != "" {
		label = fmt.Sprintf("%s (MAX %d)", strings.Join(strings.Fields(info.name), " "), uid)
	}
	return context.WithValue(ctx, relayAuthorKey{}, label)
}

func addRelayAuthor(ctx context.Context, t event.Type, payload map[string]any) {
	label, _ := ctx.Value(relayAuthorKey{}).(string)
	if label == "" || (t != event.EventMessage && t != event.EventSticker) {
		return
	}
	prefix := "[" + label + "] "
	annotate := func(m map[string]any) {
		if b, ok := m["body"].(string); ok {
			m["body"] = prefix + b
		}
		if b, ok := m["formatted_body"].(string); ok {
			m["formatted_body"] = "<b>" + html.EscapeString(prefix) + "</b>" + b
		}
	}
	annotate(payload)
	if inner, ok := payload["m.new_content"].(map[string]any); ok {
		cloned := make(map[string]any, len(inner))
		for k, v := range inner {
			cloned[k] = v
		}
		annotate(cloned)
		payload["m.new_content"] = cloned
	}
}

// -1 explicitly allows all new authors. Missing overrides inherit the YAML limit.
type limitReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func groupLimit(ctx context.Context, db limitReader, owner id.UserID, viewer, cid int64, fallback int) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT sender_limit FROM max_group_sender_limits WHERE receiver_mxid=$1 AND viewer_id=$2 AND chat_id=$3`, owner, viewer, cid).Scan(&n)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	return n, err
}

func (u *User) groupLimitCommand(ctx context.Context, room id.RoomID, cmd string) string {
	const usage = "Введите <code>Лимит 5</code>, <code>Лимит 5 50</code>, <code>Лимит 5 все</code> или <code>Лимит 5 сброс</code>. Номер группы возьмите из последнего списка «Чаты»."
	const failed = "Не удалось проверить лимит. Запросите его ещё раз."
	if u == nil || room == "" || room != u.GetControlRoom() {
		return "Управлять лимитами можно только в чате с ботом."
	}
	base := AppConfig.Sync.GroupSenderLimit
	if !AppConfig.Sync.EncryptedGhosts || base == nil || u.DB == nil {
		return "Управление лимитами для зашифрованных комнат отключено."
	}
	args := strings.Fields(cmd)
	if len(args) < 2 || len(args) > 3 {
		return usage
	}
	idx, err := strconv.Atoi(args[1])
	u.ChatListIndexMu.RLock()
	if err != nil || idx < 1 || idx > len(u.ChatListIndex) {
		u.ChatListIndexMu.RUnlock()
		return usage
	}
	cid := u.ChatListIndex[idx-1]
	u.ChatListIndexMu.RUnlock()
	u.mu.RLock()
	v, authed, kind, title := u.MaxViewerID, u.IsAuthed, u.PortalChatTypes[cid], u.PortalTitles[cid]
	active := u.PortalRooms[cid] != "" && !u.PortalIgnored[cid]
	u.mu.RUnlock()
	if !authed || v <= 0 || !active || cid >= 0 || (kind != "GROUP" && kind != "CHAT") {
		return "Выберите подключённую группу из списка «Чаты»."
	}
	db := u.DB.db
	if len(args) == 3 {
		arg := strings.ToLower(args[2])
		if arg == "сброс" {
			_, err = db.ExecContext(ctx, `DELETE FROM max_group_sender_limits WHERE receiver_mxid=$1 AND viewer_id=$2 AND chat_id=$3`, u.MXID, v, cid)
		} else {
			n := int64(-1)
			if arg != "все" && arg != "всё" {
				n, err = strconv.ParseInt(arg, 10, 32)
				if err != nil || n < 0 {
					return usage
				}
			}
			_, err = db.ExecContext(ctx, `INSERT INTO max_group_sender_limits(receiver_mxid,viewer_id,chat_id,sender_limit) VALUES ($1,$2,$3,$4)
			 ON CONFLICT(receiver_mxid,viewer_id,chat_id) DO UPDATE SET sender_limit=excluded.sender_limit`, u.MXID, v, cid, n)
		}
		if err != nil {
			return "Не удалось изменить лимит."
		}
	}
	limit, err := groupLimit(ctx, db, u.MXID, v, cid, *base)
	if err != nil {
		return failed
	}
	var count int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM max_group_senders WHERE receiver_mxid=$1 AND chat_id=$2`, u.MXID, cid).Scan(&count); err != nil {
		return failed
	}
	label := strconv.Itoa(limit)
	if limit == -1 {
		label = "без ограничений"
	} else if limit == 0 {
		label = "только бот"
	}
	return fmt.Sprintf("<b>%s</b><br/>Лимит авторов — %s. Занято мест — %d.<br/>Новые аккаунты появляются только при новых сообщениях. Снижение лимита не удаляет аккаунты.", html.EscapeString(title), label, count)
}

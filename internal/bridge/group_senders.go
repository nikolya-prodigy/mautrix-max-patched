package bridge

import (
	"context"
	"fmt"
	"html"
	"strings"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Reserve a sender before registration. Reservations survive hiding, reopening
// and restarts. A failed reservation can only switch delivery to the bot.
func (u *User) reserveGroupSender(ctx context.Context, cid, uid int64, room id.RoomID) bool {
	limit := AppConfig.Sync.GroupSenderLimit
	if limit == nil {
		return true
	}
	if *limit <= 0 || u == nil || u.DB == nil || uid <= 0 || cid >= 0 || room == "" {
		return false
	}
	tx, err := u.DB.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	// The portal is the serialization point for all writers to this quota.
	q := `SELECT 1 FROM portals WHERE receiver_mxid=$1 AND chat_id=$2 AND room_id=$3 AND NOT ignored`
	if u.DB.dialect == "postgres" {
		q += " FOR UPDATE"
	}
	var ok int
	if err = tx.QueryRowContext(ctx, q, u.MXID, cid, room).Scan(&ok); err != nil {
		return false
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM max_group_senders WHERE receiver_mxid=$1 AND chat_id=$2 AND user_id=$3)`, u.MXID, cid, uid).Scan(&exists)
	if err != nil {
		return false
	}
	if exists {
		return true
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO max_group_senders (receiver_mxid,chat_id,user_id)
 SELECT $1,$2,$3 WHERE (SELECT COUNT(*) FROM max_group_senders WHERE receiver_mxid=$1 AND chat_id=$2)<$4`, u.MXID, cid, uid, *limit)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1 && tx.Commit() == nil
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

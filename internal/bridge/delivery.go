package bridge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

func deliveryText(state string) string {
	switch state {
	case "pending":
		return "В очереди. Ожидаю соединения с MAX."
	case "sending":
		return "Ожидаю подтверждения MAX."
	case "accepted":
		return "MAX подтвердил приём. Это не означает, что собеседник прочитал сообщение."
	case "expired":
		return "Сообщение не отправлено. Истёк срок ожидания соединения с MAX."
	case "rejected":
		return "MAX отклонил отправку."
	case "cancelled":
		return "Отправка отменена."
	case "failed":
		return "Не удалось подготовить сообщение. Оно не отправлено в MAX."
	default:
		return "MAX не подтвердил отправку. Сообщение могло дойти. Проверьте чат перед повторной отправкой."
	}
}

func (u *User) wakeDelivery() {
	select {
	case u.deliveryWake <- struct{}{}:
	default:
	}
}

func (u *User) submitDelivery(ctx context.Context, item OutboxItem) {
	added, err := u.saveDelivery(item, time.Now())
	if err != nil {
		sendEncryptedNotice(ctx, item.RoomID, "Не удалось сохранить сообщение в очереди. Оно не отправлено в MAX.")
		return
	}
	if !added {
		return
	}
	u.mu.RLock()
	online := u.MaxClient != nil && u.MaxClient.IsReady()
	u.mu.RUnlock()
	if !online {
		sendEncryptedNotice(ctx, item.RoomID, fmt.Sprintf("Нет соединения с MAX. Отправка в очереди на %d с. Проверить можно командой <code>!доставка</code>.", AppConfig.Sync.OutboxTTLSeconds))
	}
	u.wakeDelivery()
}

func sendDelivery(client *maxgo.Client, item OutboxItem) error {
	if item.Type == OutboxTypeReaction {
		return client.SendReaction(item.ChatID, item.MaxMsgID, item.Emoji)
	}
	cid := client.NextCID()
	registerOutgoingCID(cid, item.MatrixEvtID)
	var err error
	switch item.Type {
	case OutboxTypeText:
		_, err = client.SendMessageCID(item.ChatID, cid, item.Text)
	case OutboxTypeReply:
		_, err = client.SendMessageWithReplyCID(item.ChatID, cid, item.Text, item.ReplyToID)
	case OutboxTypeEdit:
		_, err = client.EditMessageCID(item.ChatID, cid, item.MaxMsgID, item.Text)
	case OutboxTypeLocation:
		_, err = client.SendMessageWithAttachesCID(item.ChatID, cid, "", item.Attaches)
	default:
		err = errors.New("unsupported outbox operation")
	}
	// Retain the correlation for a late echo on an uncertain outcome.
	if errors.Is(err, maxgo.ErrRejected) {
		rollbackOutgoingCID(cid)
	}
	return err
}

func (r deliveryRecord) prepare(d *Database) (OutboxItem, error) {
	item, err := r.open()
	if err != nil {
		return item, err
	}
	if item.Type == OutboxTypeReply || item.Type == OutboxTypeEdit || item.Type == OutboxTypeReaction {
		var target int64
		err = d.db.QueryRow(`SELECT max_msg_id FROM message_mappings WHERE room_id=$1 AND matrix_event_id=$2 LIMIT 1`, r.Room, item.TargetEventID).Scan(&target)
		if err != nil || target == 0 {
			return item, errors.New("missing message in portal")
		}
		if item.Type == OutboxTypeReply {
			item.ReplyToID = target
		} else {
			item.MaxMsgID = target
		}
	}
	return item, nil
}

// One worker per login, including across replacement connections. Only a
// pending row can be claimed. Unknown outcomes are terminal.
func (u *User) drainDelivery(ctx context.Context, send func(OutboxItem) error, notify func(id.RoomID, string)) error {
	u.deliveryMu.Lock()
	defer u.deliveryMu.Unlock()
	for ctx.Err() == nil {
		r, err := u.nextDelivery()
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		u.mu.RLock()
		active := u.activeDeliveryLocked(r.deliveryAddress)
		u.mu.RUnlock()
		var outcome string
		switch {
		case !active:
			outcome = "cancelled"
		case r.state == "sending":
			outcome = "unknown"
			var n int
			if err := u.DB.db.QueryRow(`SELECT COUNT(*) FROM message_mappings WHERE room_id=$1 AND matrix_event_id=$2`, r.Room, r.Event).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				outcome = "accepted"
			}
		case time.Now().UnixMilli() >= r.Expires:
			outcome = "expired"
		case send == nil:
			return nil
		default:
			item, err := r.prepare(u.DB)
			if err != nil {
				outcome = "failed"
				break
			}
			u.mu.RLock()
			if u.MaxClient != nil && !u.MaxClient.IsReady() {
				u.mu.RUnlock()
				return nil
			}
			if !u.activeDeliveryLocked(r.deliveryAddress) || ctx.Err() != nil {
				u.mu.RUnlock()
				continue
			}
			claimed, err := r.transition(u.DB, "sending")
			u.mu.RUnlock()
			if err != nil {
				return err
			}
			if !claimed {
				continue
			}
			err = send(item)
			switch {
			case err == nil:
				outcome = "accepted"
			case errors.Is(err, maxgo.ErrRejected):
				outcome = "rejected"
			default:
				outcome = "unknown"
			}
		}
		changed, err := r.transition(u.DB, outcome)
		if err != nil {
			return err
		}
		if changed && outcome != "accepted" && outcome != "cancelled" && u.GetPortalRoom(r.Chat) == r.Room {
			notify(r.Room, deliveryText(outcome))
		}
		if outcome == "unknown" {
			return nil
		}
	}
	return nil
}

func (u *User) deliveryWorker(ctx context.Context) {
	if u.DB == nil {
		return
	}
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	var nextCleanup time.Time
	for ctx.Err() == nil {
		if time.Now().After(nextCleanup) {
			_, err := u.DB.db.Exec(`DELETE FROM max_outbox WHERE receiver_mxid=$1 AND created_ms<$2 AND state NOT IN ('pending','sending')`, u.MXID, time.Now().Add(-24*time.Hour).UnixMilli())
			if err != nil {
				log.Print("[Outbox] Failed to purge old delivery reports")
			}
			nextCleanup = time.Now().Add(time.Hour)
		}
		u.mu.RLock()
		client := u.MaxClient
		u.mu.RUnlock()
		var send func(OutboxItem) error
		if client != nil && client.IsReady() && client.ConfirmSends {
			send = func(item OutboxItem) error { return sendDelivery(client, item) }
		}
		err := u.drainDelivery(ctx, send, func(room id.RoomID, text string) { sendEncryptedNotice(ctx, room, text) })
		if err != nil {
			log.Print("[Outbox] Failed to process queue")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-u.deliveryWake:
		}
	}
}

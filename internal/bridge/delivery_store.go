package bridge

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"

	"maunium.net/go/mautrix/id"
)

// Only routing, lifetime and outcome are queryable. Bind them (except the
// mutable outcome) to the ciphertext so a row cannot be moved between logins.
type deliveryAddress struct {
	Owner            id.UserID
	Viewer           int64
	Room             id.RoomID
	Chat             int64
	Event            id.EventID
	Created, Expires int64
}

type deliveryRecord struct {
	deliveryAddress
	state   string
	payload []byte
}

func deliveryCipher() (cipher.AEAD, error) {
	secret := AppConfig.ResolveCryptoPassphrase()
	if isPlaceholderSecret(secret) {
		return nil, errors.New("missing outbox secret")
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "mautrix-max/outbox/v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (r deliveryRecord) open() (OutboxItem, error) {
	var item OutboxItem
	a, err := deliveryCipher()
	if err != nil {
		return item, err
	}
	aad, _ := json.Marshal(r.deliveryAddress)
	raw, err := a.Open(nil, nil, r.payload, aad)
	if err != nil {
		return item, err
	}
	if err = json.Unmarshal(raw, &item); err != nil {
		return item, err
	}
	if item.ChatID != r.Chat || item.RoomID != r.Room || item.MatrixEvtID != r.Event {
		return item, errors.New("invalid routing")
	}
	return item, nil
}

func (u *User) activeDeliveryLocked(r deliveryAddress) bool {
	return u.IsAuthed && u.MXID == r.Owner && r.Viewer != 0 && u.MaxViewerID == r.Viewer && r.Chat != 0 && r.Room != "" && u.PortalRooms[r.Chat] == r.Room && !u.PortalIgnored[r.Chat]
}

func (u *User) saveDelivery(item OutboxItem, now time.Time) (bool, error) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	ttl := AppConfig.Sync.OutboxTTLSeconds
	addr := deliveryAddress{u.MXID, u.MaxViewerID, item.RoomID, item.ChatID, item.MatrixEvtID, now.UnixMilli(), now.Add(time.Duration(ttl) * time.Second).UnixMilli()}
	if u.DB == nil || ttl <= 0 || !AppConfig.Sync.ManualPortals || !AppConfig.Bridge.Encryption.Require || addr.Event == "" || !u.activeDeliveryLocked(addr) {
		return false, errors.New("no active delivery target")
	}
	a, err := deliveryCipher()
	if err != nil {
		return false, err
	}
	aad, _ := json.Marshal(addr)
	raw, err := json.Marshal(item)
	if err != nil {
		return false, err
	}
	sealed := a.Seal(nil, nil, raw, aad)
	result, err := u.DB.db.Exec(`INSERT INTO max_outbox(receiver_mxid,viewer_id,room_id,chat_id,event_id,created_ms,expires_ms,state,payload)
 VALUES($1,$2,$3,$4,$5,$6,$7,'pending',$8) ON CONFLICT(receiver_mxid,event_id) DO NOTHING`, addr.Owner, addr.Viewer, addr.Room, addr.Chat, addr.Event, addr.Created, addr.Expires, sealed)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (u *User) nextDelivery() (deliveryRecord, error) {
	var r deliveryRecord
	err := u.DB.db.QueryRow(`SELECT receiver_mxid,viewer_id,room_id,chat_id,event_id,created_ms,expires_ms,state,payload
 FROM max_outbox WHERE receiver_mxid=$1 AND state IN ('pending','sending') ORDER BY seq LIMIT 1`, u.MXID).
		Scan(&r.Owner, &r.Viewer, &r.Room, &r.Chat, &r.Event, &r.Created, &r.Expires, &r.state, &r.payload)
	return r, err
}

// Persist the attempt BEFORE the network write. A restart can leave an
// uncertain outcome, never permission to blindly repeat the same write.
func (r *deliveryRecord) transition(d *Database, to string) (bool, error) {
	result, err := d.db.Exec(`UPDATE max_outbox SET state=$1,payload=NULL WHERE receiver_mxid=$2 AND viewer_id=$3 AND event_id=$4 AND state=$5`, to, r.Owner, r.Viewer, r.Event, r.state)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if n == 1 {
		r.state = to
	}
	return n == 1, err
}

func (u *User) cancelPending(chat int64) {
	if u.DB == nil || AppConfig.Sync.OutboxTTLSeconds <= 0 {
		return
	}
	query := `UPDATE max_outbox SET state='cancelled',payload=NULL WHERE receiver_mxid=$1 AND state='pending'`
	args := []any{u.MXID}
	if chat != 0 {
		query += " AND chat_id=$2"
		args = append(args, chat)
	}
	if _, err := u.DB.db.Exec(query, args...); err != nil {
		log.Print("[Outbox] Failed to cancel pending messages")
	}
}

func (u *User) cancelEvent(room id.RoomID, chat int64, event id.EventID) (bool, error) {
	result, err := u.DB.db.Exec(`UPDATE max_outbox SET state='cancelled',payload=NULL WHERE receiver_mxid=$1 AND room_id=$2 AND chat_id=$3 AND event_id=$4 AND state='pending'`, u.MXID, room, chat, event)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (u *User) deliveryStatus(room id.RoomID, chat int64, event id.EventID) string {
	u.mu.RLock()
	viewer := u.MaxViewerID
	u.mu.RUnlock()
	if u.DB == nil || viewer == 0 || u.GetPortalRoom(chat) != room {
		return "Нет активного подключения к этому чату."
	}
	query := `SELECT state FROM max_outbox WHERE receiver_mxid=$1 AND viewer_id=$2 AND room_id=$3 AND chat_id=$4`
	args := []any{u.MXID, viewer, room, chat}
	if event != "" {
		query += " AND event_id=$5"
		args = append(args, event)
	}
	var state string
	err := u.DB.db.QueryRow(query+" ORDER BY seq DESC LIMIT 1", args...).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "Нет записи об отправке за последние сутки. Вложения в очереди не сохраняются."
	}
	if err != nil {
		return "Не удалось проверить очередь."
	}
	return deliveryText(state)
}

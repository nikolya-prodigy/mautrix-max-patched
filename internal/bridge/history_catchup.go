package bridge

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

// A portal's LastMsgID comes from MAX, not a Matrix delivery receipt.
// Keep a separate lower bound and reset it whenever approval or identity changes.
func (d *Database) seedHistory(p *DBPortal, viewer, now int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p.RoomID == "" || p.Ignored {
		_, err := d.db.Exec(`DELETE FROM max_history_checkpoints WHERE receiver_mxid=$1 AND chat_id=$2`, p.ReceiverMXID, p.ChatID)
		return err
	}
	if viewer == 0 {
		return nil
	}
	_, err := d.db.Exec(`INSERT INTO max_history_checkpoints (receiver_mxid, viewer_id, chat_id, room_id, since_ms)
 VALUES ($1,$2,$3,$4,$5) ON CONFLICT(receiver_mxid,chat_id) DO UPDATE SET
 viewer_id=excluded.viewer_id,room_id=excluded.room_id,since_ms=excluded.since_ms,checked_ms=0
 WHERE max_history_checkpoints.viewer_id<>excluded.viewer_id OR max_history_checkpoints.room_id<>excluded.room_id`,
		p.ReceiverMXID, viewer, p.ChatID, p.RoomID, now)
	return err
}

type historyTarget struct {
	owner        id.UserID
	viewer, chat int64
	room         id.RoomID
}

func (t historyTarget) active(u *User) bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.IsAuthed && u.MXID == t.owner && u.MaxViewerID == t.viewer && t.room != "" && u.PortalRooms[t.chat] == t.room && !u.PortalIgnored[t.chat]
}

func (t historyTarget) since(d *Database) (int64, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var since int64
	err := d.db.QueryRow(`SELECT since_ms FROM max_history_checkpoints WHERE receiver_mxid=$1 AND viewer_id=$2 AND chat_id=$3 AND room_id=$4`, t.owner, t.viewer, t.chat, t.room).Scan(&since)
	return since, err
}

const historyOverlap = 2 * time.Minute

func (t historyTarget) finish(d *Database, since, start int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	result, err := d.db.Exec(`UPDATE max_history_checkpoints SET checked_ms=$1,since_ms=$2 WHERE receiver_mxid=$3 AND viewer_id=$4 AND chat_id=$5 AND room_id=$6 AND since_ms=$7`,
		start, max(since, start-historyOverlap.Milliseconds()), t.owner, t.viewer, t.chat, t.room, since)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("checkpoint changed")
	}
	return nil
}

// While online, keep a small overlap for in-flight events. Never move a failed
// room past a gap. Newly linked rooms already start at the moment of approval.
func (d *Database) heartbeatHistory(owner id.UserID, viewer, start, finished, now int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.db.Exec(`UPDATE max_history_checkpoints SET since_ms=$1 WHERE receiver_mxid=$2 AND viewer_id=$3 AND
 (checked_ms >= $4 OR (checked_ms=0 AND since_ms > $5)) AND since_ms < $6`,
		now-historyOverlap.Milliseconds(), owner, viewer, start, finished, now-historyOverlap.Milliseconds())
	return err
}

type historyRow struct {
	mid, ts int64
	msg     map[string]any
}
type historyFetch func(context.Context, int64, int64, int, int) (*maxgo.Packet, error)

func (t historyTarget) page(pkt *maxgo.Packet) ([]historyRow, error) {
	bad := errors.New("invalid or unrelated history page")
	if pkt == nil || pkt.Cmd == 3 || (pkt.Opcode != maxgo.OpcodeGetMessages && pkt.Opcode != 33) {
		return nil, bad
	}
	data, ok := pkt.Payload.(map[string]any)
	if !ok || data["error"] != nil {
		return nil, bad
	}
	matches := func(v any) bool {
		if v == nil {
			return true
		} // GetMessagesSync already correlates the response by sequence.
		cid := parseMaxInt64(v)
		return cid == t.chat || (cid == 0 && t.chat == t.viewer)
	}
	chat, _ := data["chat"].(map[string]any)
	if !matches(data["chatId"]) || !matches(chat["id"]) {
		return nil, bad
	}
	for _, key := range []string{"messages", "history", "items", "msgs"} {
		raw, ok := data[key].([]any)
		if !ok {
			continue
		}
		rows := make([]historyRow, 0, len(raw))
		for _, v := range raw {
			m, _ := v.(map[string]any)
			mid, ts := parseMaxInt64(m["id"]), parseMaxInt64(m["time"])
			if ts == 0 {
				ts = parseMaxInt64(m["date"])
			}
			if mid == 0 || ts <= 0 || !matches(m["chatId"]) {
				return nil, bad
			}
			rows = append(rows, historyRow{mid, ts, m})
		}
		return rows, nil
	}
	return nil, bad
}

// Read newest first with one lookahead row to distinguish an exact fit from
// truncation. Timestamp cursors can include the boundary row on the next page.
func (t historyTarget) collect(ctx context.Context, fetch historyFetch, since, until int64, limit int) ([]historyRow, bool, error) {
	seen := make(map[int64]bool)
	rows := make([]historyRow, 0, limit)
	cursor := until
	for {
		count := min(50, limit+2-len(rows))
		pkt, err := fetch(ctx, t.chat, cursor, 0, count)
		if err != nil {
			return nil, false, err
		}
		page, err := t.page(pkt)
		if err != nil {
			return nil, false, err
		}
		oldest := cursor
		for _, row := range page {
			oldest = min(oldest, row.ts)
			if row.ts >= since && !seen[row.mid] {
				seen[row.mid] = true
				rows = append(rows, row)
			}
		}
		if len(rows) > limit || len(page) < count || oldest < since {
			break
		}
		if oldest >= cursor || len(rows) == 0 {
			return nil, false, errors.New("history cursor stalled")
		}
		cursor = oldest
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].ts == rows[j].ts {
			return rows[i].mid < rows[j].mid
		}
		return rows[i].ts < rows[j].ts
	})
	if len(rows) > limit {
		return rows[len(rows)-limit:], true, nil
	}
	return rows, false, nil
}

func (r historyRow) replayable() bool {
	if r.msg["status"] == "REMOVED" || r.msg["status"] == "DELETED" || r.msg["type"] == "CONTROL" {
		return false
	}
	if event, _ := r.msg["event"].(string); event == "pin" || event == "unpin" {
		return false
	}
	attaches, _ := r.msg["attaches"].([]any)
	for _, v := range attaches {
		a, _ := v.(map[string]any)
		if a["_type"] == "CALL" || a["_type"] == "CONTROL" {
			return false
		}
	}
	return true
}

func (t historyTarget) replay(ctx context.Context, u *User, row historyRow) (sent bool, err error) {
	// This worker runs outside RouteUserPacket's panic guard.
	defer func() {
		if recover() != nil {
			sent = false
			err = errors.New("history event processing failed")
		}
	}()
	if !row.replayable() {
		return false, nil
	}
	unlock := lockUserChat(u, t.chat)
	defer unlock()
	if ctx.Err() != nil || !t.active(u) || !AppConfig.Bridge.Encryption.Require || !AppConfig.Sync.ManualPortals {
		return false, errors.New("inactive portal")
	}
	if evt, err := u.DB.GetEventIDForMaxMsgID(row.mid, t.room); err != nil || evt != "" {
		return false, err
	}
	evt := getEventIDForMaxMsgID(row.mid, t.room)
	missing := evt == ""
	if missing {
		// A failed send can leave a transient dedup flag with no event behind.
		key := fmt.Sprintf("%s_%d", t.room, row.mid)
		processedMsgIDs.Delete(key)
		handleOpcodeMessage(ctx, u, &maxgo.Packet{Opcode: maxgo.OpcodeRecvMessage, Payload: map[string]any{
			"chatId": maxgo.NewMaxID(t.chat), "message": row.msg, "force_fresh": false,
		}})
		evt = getEventIDForMaxMsgID(row.mid, t.room)
		if evt == "" {
			processedMsgIDs.Delete(key)
			return false, errors.New("delivery not confirmed")
		}
	}
	// Do not advance on an in-memory mapping alone.
	if saved, err := u.DB.GetEventIDForMaxMsgID(row.mid, t.room); err != nil || saved == "" {
		return missing, u.DB.SaveMessageMapping(row.mid, t.room, evt, 0, "")
	}
	return missing, nil
}

func (u *User) historyTargets() []historyTarget {
	u.mu.RLock()
	defer u.mu.RUnlock()
	var targets []historyTarget
	for chat, room := range u.PortalRooms {
		if chat != 0 && room != "" && !u.PortalIgnored[chat] && !isMaxSystemBotChatIDForUser(u, chat) {
			targets = append(targets, historyTarget{u.MXID, u.MaxViewerID, chat, room})
		}
	}
	return targets
}

func (t historyTarget) check(ctx context.Context, u *User, fetch historyFetch, start int64, limit int) (int, bool, error) {
	if !t.active(u) {
		return 0, false, nil
	}
	since, err := t.since(u.DB)
	// Authentication can save this portal while an earlier room is being
	// checked. In that case the first approved timestamp is later than the
	// connection-wide snapshot. Never move it back to include older history.
	if since > start && since <= time.Now().UnixMilli() {
		start = time.Now().UnixMilli()
	}
	if err != nil || since <= 0 || since > start {
		return 0, false, errors.New("invalid history checkpoint")
	}
	query, cancel := context.WithTimeout(ctx, 25*time.Second)
	rows, truncated, err := t.collect(query, fetch, since, start, limit)
	cancel()
	if err != nil {
		return 0, false, err
	}
	if current, err := t.since(u.DB); err != nil || current != since {
		return 0, false, errors.New("checkpoint changed during query")
	}
	count := 0
	for _, row := range rows {
		sent, err := t.replay(ctx, u, row)
		if sent {
			count++
		}
		if err != nil {
			return count, truncated, err
		}
	}
	if ctx.Err() != nil || !t.active(u) {
		return count, truncated, errors.New("portal no longer active")
	}
	return count, truncated, t.finish(u.DB, since, start)
}

func (u *User) watchHistory(parent context.Context, client *maxgo.Client, done <-chan struct{}) {
	if done == nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()
	u.catchupMu.Lock()
	defer u.catchupMu.Unlock()
	start := time.Now().UnixMilli()
	u.mu.RLock()
	viewer, owner := u.MaxViewerID, u.MXID
	active := viewer != 0 && u.IsAuthed && u.MaxClient == client && u.Token != ""
	u.mu.RUnlock()
	if !active || !client.IsReady() || client.ConnectionDone() != done {
		return
	}
	targets := u.historyTargets()
	limit := AppConfig.Sync.CatchupLimit
	var recovered, failed, limited int
	for _, t := range targets {
		if ctx.Err() != nil || client.ConnectionDone() != done || t.viewer != viewer || !AppConfig.Bridge.Encryption.Require || !AppConfig.Sync.ManualPortals || limit <= 0 {
			return
		}
		p := &DBPortal{ReceiverMXID: owner, ChatID: t.chat, RoomID: t.room}
		if !t.active(u) {
			continue
		}
		if err := u.DB.seedHistory(p, viewer, start); err != nil {
			failed++
			continue
		}
		roomCtx, stop := context.WithTimeout(ctx, 3*time.Minute)
		n, cut, err := t.check(roomCtx, u, client.GetMessagesSync, start, limit)
		stop()
		recovered += n
		if err != nil {
			failed++
		}
		if cut {
			limited++
		}
	}
	if ctx.Err() != nil || client.ConnectionDone() != done {
		return
	}
	summary := fmt.Sprintf("Сверка истории. Комнат — %d, восстановлено сообщений — %d.", len(targets), recovered)
	if failed > 0 {
		summary += fmt.Sprintf(" Не удалось проверить до конца — %d. Повторю после переподключения.", failed)
	}
	if limited > 0 {
		summary += fmt.Sprintf(" В %d чатах проверены только последние %d сообщений. Для более ранних используйте <code>!история [количество]</code> в нужной комнате.", limited, limit)
	}
	u.mu.Lock()
	if u.MaxClient != client || u.MaxViewerID != viewer {
		u.mu.Unlock()
		return
	}
	room := u.ControlRoomID
	u.catchupStatus = "<br/>" + summary
	u.mu.Unlock()
	log.Printf("[Catchup] rooms=%d recovered=%d incomplete=%d limited=%d", len(targets), recovered, failed, limited)
	if room != "" && recovered+failed+limited > 0 {
		sendEncryptedNotice(ctx, room, summary)
	}

	finished := time.Now().UnixMilli()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil || !client.IsReady() || client.ConnectionDone() != done {
				return
			}
			if err := u.DB.heartbeatHistory(owner, viewer, start, finished, time.Now().UnixMilli()); err != nil {
				log.Print("[Catchup] Checkpoint update failed")
			}
		}
	}
}

package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maunium.net/go/mautrix/id"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

func historyPacket(chat int64, rows ...any) *maxgo.Packet {
	return &maxgo.Packet{Cmd: 1, Opcode: maxgo.OpcodeGetMessages, Payload: map[string]any{"chatId": chat, "messages": rows}}
}
func historyMessage(mid, ts int64) map[string]any {
	return map[string]any{"id": mid, "time": ts, "sender": int64(4321), "text": "test"}
}

func TestHistoryPages(t *testing.T) {
	target := historyTarget{chat: -7, viewer: 1}
	fetch := func(ctx context.Context, chat, from int64, fwd, back int) (*maxgo.Packet, error) {
		if fwd != 0 || chat != -7 || back > 50 {
			t.Fatal("wrong request")
		}
		var rows []any
		for i := from; i >= 1 && len(rows) < back; i-- {
			rows = append(rows, historyMessage(i, i))
		}
		return historyPacket(chat, rows...), nil
	}
	for _, limit := range []int{1, 49, 50, 51, 60, 61, 62, 200} {
		rows, cut, err := target.collect(t.Context(), fetch, 40, 100, limit)
		if err != nil || cut != (limit < 61) || len(rows) != min(61, limit) {
			t.Fatalf("limit %d got %d cut %v err %v", limit, len(rows), cut, err)
		}
		for i, r := range rows {
			if r.mid != int64(101-len(rows)+i) {
				t.Fatal("wrong order or duplicate")
			}
		}
	}
	for _, pkt := range []*maxgo.Packet{
		nil, {}, historyPacket(7), historyPacket(-7, map[string]any{"time": 2}), historyPacket(-7, map[string]any{"id": 2, "time": 2, "chatId": 7}),
	} {
		if _, err := target.page(pkt); err == nil {
			t.Fatal("unrelated or malformed response")
		}
	}
}

func TestHistoryScopeAndFailure(t *testing.T) {
	u, _ := setupSyncPolicyTest(t, SyncConfig{CatchupLimit: 20, ManualPortals: true})
	u.DB = initTestDB(t)
	u.PortalRooms[-7] = "!group:example.test"
	u.PortalRooms[7] = "!hidden:example.test"
	u.PortalIgnored[7] = true
	u.SavePortal(-7)
	ts := u.historyTargets()
	if len(ts) != 1 || ts[0].chat != -7 {
		t.Fatal("approval scope")
	}
	target := ts[0]
	since, err := target.since(u.DB)
	if err != nil || since <= 0 {
		t.Fatal("missing initial checkpoint", err)
	}
	start := since + 600000
	_, _, err = target.check(t.Context(), u, func(context.Context, int64, int64, int, int) (*maxgo.Packet, error) {
		return nil, context.DeadlineExceeded
	}, start, 20)
	if err == nil {
		t.Fatal("timeout ignored")
	}
	if err = u.DB.heartbeatHistory(u.MXID, 1, start, start+50, start+600000); err != nil {
		t.Fatal(err)
	}
	if after, _ := target.since(u.DB); after != since {
		t.Fatal("heartbeat skipped failed check")
	}
	if err = target.finish(u.DB, since, start); err != nil {
		t.Fatal(err)
	}
	if err = u.DB.heartbeatHistory(u.MXID, 1, start, start+50, start+600000); err != nil {
		t.Fatal(err)
	}
	if after, _ := target.since(u.DB); after != start+480000 {
		t.Fatal("bad overlap", after)
	}
	other := target
	other.viewer++
	if _, err = other.since(u.DB); err == nil {
		t.Fatal("checkpoint crossed account")
	}
	other = target
	other.owner = "@bob:example.test"
	if _, err = other.since(u.DB); err == nil {
		t.Fatal("checkpoint crossed owner")
	}
	_, _, err = target.check(t.Context(), u, func(context.Context, int64, int64, int, int) (*maxgo.Packet, error) {
		u.PortalIgnored[-7] = true
		u.SavePortal(-7)
		return historyPacket(-7, historyMessage(91, start+500000)), nil
	}, start+600000, 20)
	if err == nil {
		t.Fatal("accepted after portal disabled")
	}
	if _, err = target.since(u.DB); err == nil {
		t.Fatal("retained revoked checkpoint")
	}
	u.DeletePortal(-7)
}

func TestHistoryEncryptedReplay(t *testing.T) {
	limit := 20
	u, _ := setupSyncPolicyTest(t, SyncConfig{CatchupLimit: 20, ManualPortals: true, EncryptedGhosts: true, GroupSenderLimit: &limit, IsolateContacts: true, TrackGhostUsage: true})
	AppConfig.Bridge.Encryption.Require = true
	u.DB = initTestDB(t)
	globalDB = u.DB
	const room id.RoomID = "!group:example.test"
	readyEncryptedRooms.Store(room, true)
	t.Cleanup(func() { readyEncryptedRooms.Delete(room) })
	u.PortalRooms[-7], u.PortalChatTypes[-7] = room, "GROUP"
	u.SavePortal(-7)
	target := u.historyTargets()[0]
	since, _ := target.since(u.DB)
	start := time.Now().UnixMilli() + 1000
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/state/m.room.encryption"):
			fmt.Fprint(w, `{"algorithm":"m.megolm.v1.aes-sha2"}`)
		case strings.HasSuffix(path, "/members"):
			fmt.Fprint(w, `{"chunk":[{"type":"m.room.member","state_key":"@alice:example.test","room_id":"!group:example.test","sender":"@alice:example.test","content":{"membership":"join"}}]}`)
		case strings.Contains(path, "/send/m.room.encrypted/"):
			fmt.Fprintf(w, `{"event_id":"$encrypted%d"}`, sent.Add(1))
		case strings.HasSuffix(path, "/register"):
			var reg struct{ Username string }
			if json.NewDecoder(r.Body).Decode(&reg) != nil || reg.Username != "maxbot" {
				t.Error("registered a new group ghost")
			}
			fmt.Fprint(w, `{"user_id":"@maxbot:example.test"}`)
		case strings.Contains(path, "/send/"), strings.HasSuffix(path, "/createRoom"):
			t.Error("unexpected side effect", path)
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer server.Close()
	if err := as.SetHomeserverURL(server.URL); err != nil {
		t.Fatal(err)
	}
	as.BotClient().Crypto = testBridgeCrypto{}
	t.Cleanup(func() {
		DeleteRoomChatIDMapping(room)
		lastEditedTexts.Delete(int64(901001))
		processedMsgIDs.Delete(string(room) + "_901001")
	})
	fetch := func(context.Context, int64, int64, int, int) (*maxgo.Packet, error) {
		return historyPacket(-7, historyMessage(901001, since+1), historyMessage(901002, since+1), historyMessage(901003, since-1), map[string]any{"id": 901004, "status": "DELETED", "time": since + 1}), nil
	}
	if err := u.DB.SaveMessageMapping(901002, room, "$live", 0, ""); err != nil {
		t.Fatal(err)
	}
	processedMsgIDs.Store(string(room)+"_901001", true)
	as.BotClient().Crypto = nil
	if n, _, err := target.check(t.Context(), u, fetch, start, 20); err == nil || n != 0 || sent.Load() != 0 {
		t.Fatal("unconfirmed delivery was accepted")
	}
	if current, err := target.since(u.DB); err != nil || current != since {
		t.Fatal("checkpoint advanced after failed delivery")
	}
	as.BotClient().Crypto = testBridgeCrypto{}
	for i := 0; i < 2; i++ {
		n, cut, err := target.check(t.Context(), u, fetch, start+int64(i), 20)
		if err != nil || cut || n != 1-i || sent.Load() != 1 {
			t.Fatalf("attempt %d n %d cut %v sends %d err %v", i, n, cut, sent.Load(), err)
		}
		clearRoomMsgMappings(room)
	}
}

func TestHistoryConcurrentFirstLogin(t *testing.T) {
	u, _ := setupSyncPolicyTest(t, SyncConfig{CatchupLimit: 20, ManualPortals: true})
	u.DB = initTestDB(t)
	start := time.Now().UnixMilli() - 50
	u.PortalRooms[-7] = "!group:example.test"
	u.SavePortal(-7)
	defer u.DeletePortal(-7)
	target := u.historyTargets()[0]
	since, err := target.since(u.DB)
	if err != nil || since <= start {
		t.Fatal("missing new approval")
	}
	n, cut, err := target.check(t.Context(), u, func(_ context.Context, chat, from int64, _, _ int) (*maxgo.Packet, error) {
		if from < since {
			t.Fatal("query predates approval")
		}
		return historyPacket(chat, historyMessage(1, start)), nil
	}, start, 20)
	if err != nil || n != 0 || cut {
		t.Fatal("initial sync raced with approval", n, cut, err)
	}
}

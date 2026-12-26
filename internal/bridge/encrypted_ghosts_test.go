package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type testBridgeCrypto struct{ mautrix.CryptoHelper }

func (testBridgeCrypto) Encrypt(context.Context, id.RoomID, event.Type, any) (*event.EncryptedEventContent, error) {
	return &event.EncryptedEventContent{Algorithm: id.AlgorithmMegolmV1, MegolmCiphertext: []byte("encrypted")}, nil
}

func TestEncryptedGhost(t *testing.T) {
	limit := 1
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true, EncryptedGhosts: true, TrackGhostUsage: true, GroupSenderLimit: &limit})
	AppConfig.Bridge.Encryption.Require = true
	u.DB = initTestDB(t)
	globalDB = u.DB
	ctx := t.Context()
	const room id.RoomID = "!direct:example.test"
	const peer int64 = 8001
	const cid int64 = 8000
	const ghost = "@max_8001:example.test"
	const alias = "Private contact"
	u.PortalTitles[cid], u.PortalRooms[cid], u.PortalChatTypes[cid] = alias, room, "DIALOG"
	u.PortalBadgedAvatars[cid] = "mxc://example.test/abc"
	u.SavePortal(cid)
	senderProfiles.Clear()
	readyEncryptedRooms.Store(room, true)
	t.Cleanup(func() { senderProfiles.Clear(); readyEncryptedRooms.Delete(room); DeleteRoomChatIDMapping(room) })
	var mu sync.Mutex
	joined := false
	var sender, display, avatar string
	var registrations int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := r.URL.Path
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(path, "/register"):
			var req struct{ Username string }
			json.Unmarshal(body, &req)
			if req.Username != "maxbot" {
				registrations++
			}
			fmt.Fprintf(w, `{"user_id":"@%s:example.test"}`, req.Username)
		case strings.Contains(path, "/state/m.room.encryption"):
			fmt.Fprint(w, `{"algorithm":"m.megolm.v1.aes-sha2"}`)
		case strings.HasSuffix(path, "/members"):
			members := []string{string(u.MXID), "@maxbot:example.test"}
			if joined {
				members = append(members, ghost)
			}
			var chunk []map[string]any
			for _, m := range members {
				chunk = append(chunk, map[string]any{"type": "m.room.member", "state_key": m, "room_id": room, "sender": m, "content": map[string]string{"membership": "join"}})
			}
			json.NewEncoder(w).Encode(map[string]any{"chunk": chunk})
		case strings.Contains(path, "/state/m.room.member/"):
			var member event.MemberEventContent
			json.Unmarshal(body, &member)
			if r.URL.Query().Get("user_id") != ghost {
				t.Error("wrong profile actor")
			}
			display, avatar = member.Displayname, string(member.AvatarURL)
			fmt.Fprint(w, `{"event_id":"$profile"}`)
		case strings.Contains(path, "/profile/"):
			if strings.Contains(string(body), alias) {
				t.Error("leaked private name to global profile")
			}
			fmt.Fprint(w, "{}")
		case strings.HasSuffix(path, "/join") || strings.Contains(path, "/join/"):
			if r.URL.Query().Get("user_id") == ghost {
				joined = true
			}
			fmt.Fprintf(w, `{"room_id":%q}`, room)
		case strings.Contains(path, "/send/"):
			if !strings.Contains(path, "/send/m.room.encrypted/") || strings.Contains(string(body), "plaintext") {
				t.Error("sent plaintext")
			}
			sender = r.URL.Query().Get("user_id")
			fmt.Fprint(w, `{"event_id":"$encrypted"}`)
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer server.Close()
	if err := as.SetHomeserverURL(server.URL); err != nil {
		t.Fatal(err)
	}
	as.BotClient().Crypto = testBridgeCrypto{}
	if u.encryptedPortalGhost(ctx, cid, peer+1, room, true) != nil {
		t.Fatal("unrelated sender accepted")
	}
	u.PortalIgnored[cid] = true
	if u.encryptedPortalGhost(ctx, cid, peer, room, true) != nil {
		t.Fatal("hidden DM")
	}
	u.PortalIgnored[cid] = false
	intent := u.encryptedPortalGhost(ctx, cid, 0, room, false)
	if intent == nil || intent.UserID != ghost {
		t.Fatal("missing DM ghost")
	}
	if encryptedSender(room, "@bob:example.test", intent).UserID != as.BotMXID() || encryptedSender("!else:example.test", u.MXID, intent).UserID != as.BotMXID() {
		t.Fatal("cross-room or cross-owner sender")
	}
	if _, err := sendEventWithRelayedMarker(ctx, intent, room, event.EventMessage, map[string]any{"body": "plaintext"}, 0); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if registrations != 1 || sender != ghost || display != alias || avatar != "mxc://example.test/abc" {
		t.Fatalf("registrations %d sender %s display %q avatar %q", registrations, sender, display, avatar)
	}
}

func TestGroupLimitCommand(t *testing.T) {
	limit := 1
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, EncryptedGhosts: true, GroupSenderLimit: &limit})
	u.DB = initTestDB(t)
	u.ControlRoomID = "!control:example.test"
	const room = "!group:example.test"
	u.PortalRooms[-10] = room
	u.PortalChatTypes[-10] = "GROUP"
	u.PortalTitles[-10] = "Group"
	u.SavePortal(-10)
	u.SetChatListIndex([]int64{-10})
	ctx := t.Context()
	cmd := func(arg string) string {
		return u.groupLimitCommand(ctx, u.ControlRoomID, normalizeCommand("Лимит 1 "+arg))
	}
	reserve := func(uid int64) bool { return u.reserveGroupSender(ctx, -10, uid, room) }
	if ok, full := u.claimGroupSender(ctx, -10, 101, room); !ok || full != 1 {
		t.Fatal("missing quota alert")
	}
	if ok, full := u.claimGroupSender(ctx, -10, 101, room); !ok || full != 0 {
		t.Fatal("repeat quota alert")
	}
	if ok, full := u.claimGroupSender(ctx, -10, 102, room); ok || full != 0 {
		t.Fatal("overflow should not alert again")
	}
	if !reserve(101) || reserve(102) {
		t.Fatal("default quota")
	}
	u.groupLimitCommand(ctx, room, "лимит 1 все")
	cmd("-1")
	if reserve(102) {
		t.Fatal("invalid override")
	}
	cmd("2")
	if ok, full := u.claimGroupSender(ctx, -10, 102, room); !ok || full != 2 || reserve(103) {
		t.Fatal("new quota")
	}
	cmd("ВСЕ")
	if !reserve(103) {
		t.Fatal("unlimited")
	}
	if n, _ := groupLimit(ctx, u.DB.db, "@other:example.test", u.MaxViewerID, -10, 1); n != 1 {
		t.Error("other login affected")
	}
	if n, _ := groupLimit(ctx, u.DB.db, u.MXID, u.MaxViewerID, -11, 1); n != 1 {
		t.Error("other group affected")
	}
	cmd("0")
	if reserve(101) {
		t.Error("bot only")
	}
	cmd("сброс")
	if !reserve(101) || reserve(104) {
		t.Fatal("reset should preserve used slots")
	}
	if !strings.Contains(cmd(""), "Занято мест — 3") {
		t.Error("wrong usage")
	}
}

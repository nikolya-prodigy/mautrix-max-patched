package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/appservice"
)

// Count observable Matrix side effects, including registration without a portal.
type matrixRecorder struct {
	mu                    sync.Mutex
	registrations         []string
	rooms                 []string
	messages              int
	reactions, redactions int
}

func (m *matrixRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/register"):
		var req struct{ Username string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.registrations = append(m.registrations, req.Username)
		fmt.Fprintf(w, `{"user_id":"@%s:example.test"}`, req.Username)
	case strings.HasSuffix(r.URL.Path, "/createRoom"):
		var req struct {
			Alias string `json:"room_alias_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.rooms = append(m.rooms, req.Alias)
		fmt.Fprintf(w, `{"room_id":"!portal%d:example.test"}`, len(m.rooms))
	case strings.Contains(r.URL.Path, "/send/m.reaction/"):
		m.reactions++
		fmt.Fprintf(w, `{"event_id":"$reaction%d"}`, m.reactions)
	case strings.Contains(r.URL.Path, "/redact/"):
		m.redactions++
		fmt.Fprintf(w, `{"event_id":"$redaction%d"}`, m.redactions)
	case strings.Contains(r.URL.Path, "/send/m.room.message/"):
		m.messages++
		fmt.Fprintf(w, `{"event_id":"$test%d"}`, m.messages)
	default:
		fmt.Fprint(w, `{}`)
	}
}

func setupSyncPolicyTest(t *testing.T, cfg SyncConfig) (*User, *matrixRecorder) {
	t.Helper()
	resetContactTestCaches(t)
	rec := &matrixRecorder{}
	server := httptest.NewServer(rec)
	oldAS, oldCfg, oldDB := as, AppConfig, globalDB
	globalDB = nil
	t.Cleanup(func() {
		server.Close()
		as, AppConfig, globalDB = oldAS, oldCfg, oldDB
		ghostIntents.Clear()
		ghostDisplayNames.Clear()
		ghostRoomMembership.Clear()
		ghostPresenceCache.Clear()
		chatToUserID.Clear()
		clearRoomMsgMappings("!group:example.test")
		lastEditedTexts.Delete(901001)
	})
	var err error
	as, err = appservice.CreateFull(appservice.CreateOpts{
		HomeserverDomain: "example.test", HomeserverURL: server.URL,
		Registration: &appservice.Registration{ID: "max", SenderLocalpart: "maxbot", AppToken: "dummy", ServerToken: "dummy2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	AppConfig = Config{Sync: cfg}
	u := NewUser(&DBUser{MXID: "@alice:example.test", MaxViewerID: 1, IsAuthed: true, SpaceRoomID: "!space:example.test"}, nil)
	return u, rec
}

func TestLazyGhostSync(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{LazyGhosts: true, Limit: 50})
	ctx := context.Background()
	parts := make(map[string]interface{})
	contacts := make([]interface{}, 0, 100)
	for uid := int64(6000); uid < 6100; uid++ {
		parts[fmt.Sprint(uid)] = int64(1)
		contacts = append(contacts, map[string]interface{}{"id": uid, "firstName": fmt.Sprintf("User %d", uid)})
	}
	data := map[string]interface{}{
		"contacts": []interface{}{map[string]interface{}{"id": int64(9001), "firstName": "Example"}},
		"chats":    []interface{}{map[string]interface{}{"id": int64(-1234), "type": "GROUP", "title": "Test", "participants": parts}},
	}
	if pending := processAuthPayload(ctx, as, u, data); len(pending) != 0 {
		t.Fatalf("queued %d group members", len(pending))
	}
	handleOpcodeContacts(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{"contacts": contacts}})
	handleOpcodeContactUpdate(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{"contact": contacts[0]}})
	if name, _ := lookupCachedOrDBContact(6000); name != "User 6000" {
		t.Fatalf("missing cached name: %q", name)
	}
	if len(u.PortalChatTypes) != 1 {
		t.Fatalf("unexpected portals: %v", u.PortalChatTypes)
	}
	u.PortalRooms[-1234] = "!group:example.test"
	u.PortalLastEvent[-1234] = "$last"
	handleOpcodeReadReceipt(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{"chatId": int64(-1234), "userId": int64(6000)}})
	if passiveRoomGhost(ctx, 6000, "!group:example.test") != nil {
		t.Fatal("unexpected passive ghost")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.registrations) != 0 || len(rec.rooms) != 0 {
		t.Fatalf("unexpected registrations %v or rooms %v", rec.registrations, rec.rooms)
	}
}

func TestLazyGhostMessage(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{LazyGhosts: true})
	u.PortalRooms[-1234] = "!group:example.test"
	u.PortalChatTypes[-1234] = "GROUP"
	contactNames.Store(int64(6001), "Alice")
	handleOpcodeMessage(context.Background(), u, &maxgo.Packet{Payload: map[string]interface{}{
		"chatId": int64(-1234), "message": map[string]interface{}{"sender": int64(6001), "id": int64(901001), "text": "Example"},
	}})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.registrations) != 1 || rec.registrations[0] != "max_6001" || rec.messages != 1 {
		t.Fatalf("registrations %v, messages %d", rec.registrations, rec.messages)
	}
}

func TestDefaultGhostPolicy(t *testing.T) {
	_, rec := setupSyncPolicyTest(t, SyncConfig{})
	contactNames.Store(int64(6002), "Bob")
	if passiveGhost(context.Background(), 6002) == nil {
		t.Fatal("default sync must still create ghosts")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.registrations) != 1 || rec.registrations[0] != "max_6002" {
		t.Fatalf("registrations %v", rec.registrations)
	}
}

func TestManualPortalsBlockPassiveEvents(t *testing.T) {
	// Manual mode wins over the individual automatic creation switches.
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, CreateDMs: true, CreateGroups: true, CreateChannels: true})
	ctx := context.Background()
	chats := []interface{}{
		map[string]interface{}{"id": int64(-55), "type": "GROUP", "title": "Private group"},
		map[string]interface{}{"id": int64(56), "type": "BROADCAST", "title": "Channel"},
		map[string]interface{}{"id": int64(57), "type": "DIALOG"},
		map[string]interface{}{"id": int64(1), "type": "DIALOG"},
	}
	if got := processAuthPayload(ctx, as, u, map[string]interface{}{"chats": chats}); len(got) != 0 {
		t.Fatalf("queued %v", got)
	}
	for _, cid := range []int64{-55, -56, 57, 1, 0, -58, 59} {
		handleOpcodeMessage(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{
			"chatId": cid, "message": map[string]interface{}{"sender": int64(80), "id": int64(888), "text": "Example"},
		}})
		handleOpcodeReaction(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{
			"chatId": cid, "messageId": int64(888), "senderId": int64(80), "reactionInfo": map[string]interface{}{"yourReaction": "+"},
		}})
	}
	processHistoryResponse(ctx, u, -55, "", &maxgo.Packet{Payload: map[string]interface{}{"messages": []interface{}{
		map[string]interface{}{"sender": int64(80), "id": int64(888), "text": "Example"},
	}}})
	handleOpcodeMessage(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{
		"chat":    map[string]interface{}{"id": int64(60), "type": "CHANNEL", "title": "News"},
		"message": map[string]interface{}{"sender": int64(80), "id": int64(889), "text": "News"},
	}})
	u.RebuildChatListIndex()
	for _, cid := range []int64{-55, -56, 57, 1, -58, 59, -60} {
		found := false
		for _, listed := range u.ChatListIndex {
			if cid == listed {
				found = true
			}
		}
		if !found {
			t.Fatalf("chat %d missing from %v", cid, u.ChatListIndex)
		}
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.registrations) != 0 || len(rec.rooms) != 0 || rec.messages != 0 {
		t.Fatalf("registrations %v, rooms %v, messages %d", rec.registrations, rec.rooms, rec.messages)
	}
}

func TestManualPortalApprovalSurvivesReload(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true})
	ctx := context.Background()
	db := initTestDB(t)
	u.DB = db
	u.rememberUnbridgedChat(-55)
	u.rememberUnbridgedChat(55)
	rid := openPortalRoom(ctx, as, u, -55, "My group", "GROUP", "")
	if rid == "" {
		t.Fatal("explicit creation failed")
	}
	t.Cleanup(func() { DeleteRoomChatIDMapping(rid); clearRoomMsgMappings(rid) })
	reloaded := NewUser(&DBUser{MXID: u.MXID, MaxViewerID: 1}, db)
	processAuthPayload(ctx, as, reloaded, map[string]interface{}{"chats": []interface{}{}})
	if reloaded.GetPortalRoom(-55) != rid || reloaded.GetPortalRoom(55) != "" {
		t.Fatal("approval lost or applied to another chat")
	}
	other := NewUser(&DBUser{MXID: "@bob:example.test", MaxViewerID: 2}, db)
	if getOrCreatePortalRoom(ctx, as, other, -55, "Test", "GROUP", "") != "" {
		t.Fatal("another user inherited the room")
	}
	reloaded.PortalIgnored[-55] = true
	reloaded.SavePortal(-55)
	hidden := NewUser(&DBUser{MXID: u.MXID, MaxViewerID: 1}, db)
	if hidden.GetPortalRoom(-55) != "" {
		t.Fatal("hidden room reactivated")
	}
	handleOpcodeReaction(ctx, hidden, &maxgo.Packet{Payload: map[string]interface{}{"chatId": int64(-55), "messageId": int64(123)}})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.rooms) != 1 {
		t.Fatalf("room creations %v", rec.rooms)
	}
}

func TestManualPortalConfigReload(t *testing.T) {
	oldCfg, oldPath := AppConfig, configPath
	t.Cleanup(func() { AppConfig, configPath = oldCfg, oldPath })
	AppConfig = Config{}
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("sync: {manual_portals: true, lazy_ghosts: true, auto_create_dms_on_message: true, track_ghost_usage: true}")
	if err := LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(""); err != nil {
		t.Fatal(err)
	}
	AppConfig.Sync = SyncConfig{}
	if err := ReloadConfig(); err != nil || !AppConfig.Sync.ManualPortals || !AppConfig.Sync.LazyGhosts || !AppConfig.Sync.AutoCreateDMsOnMessage || !AppConfig.Sync.TrackGhostUsage {
		t.Fatalf("sync policy lost after save: %+v, %v", AppConfig.Sync, err)
	}
	write("sync: {manual_portals: false, limit: invalid}")
	if err := ReloadConfig(); err == nil || !AppConfig.Sync.ManualPortals {
		t.Fatalf("failed reload changed the sync policy: %+v, %v", AppConfig.Sync, err)
	}
	write("sync: {auto_create_dms_on_message: true}")
	if err := ReloadConfig(); err == nil || !AppConfig.Sync.ManualPortals {
		t.Fatal("auto DM setting without manual mode must not enable legacy behavior")
	}
	write("sync: {limit: 50}")
	if err := ReloadConfig(); err != nil || AppConfig.Sync.useLazyGhosts() || AppConfig.Sync.AutoCreateDMsOnMessage || AppConfig.Sync.TrackGhostUsage {
		t.Fatalf("expected legacy defaults: %+v, %v", AppConfig.Sync, err)
	}
}

func TestIncomingDMPolicy(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, AutoCreateDMsOnMessage: true, CreateDMs: true, CreateGroups: true, CreateChannels: true})
	ctx := context.Background()
	const peer, cid, mid int64 = 6101, 6100, 901011
	contactNames.Store(peer, "Alice")
	t.Cleanup(func() {
		DeleteRoomChatIDMapping("!portal1:example.test")
		clearRoomMsgMappings("!portal1:example.test")
		lastEditedTexts.Delete(mid)
	})
	processAuthPayload(ctx, as, u, map[string]interface{}{"chats": []interface{}{
		map[string]interface{}{"id": cid, "type": "DIALOG", "lastMessage": map[string]interface{}{"id": mid - 1}},
	}})
	msg := map[string]interface{}{"sender": peer, "id": mid, "text": "Hello"}
	payload := map[string]interface{}{"chatId": cid, "message": msg}
	pkt := &maxgo.Packet{Opcode: maxgo.OpcodeRecvMessage, Payload: payload}
	handleOpcodeMessage(ctx, u, pkt) // history replay
	processHistoryResponse(ctx, u, cid, "", &maxgo.Packet{Payload: map[string]interface{}{"messages": []interface{}{msg}}})
	handleOpcodeReaction(ctx, u, &maxgo.Packet{Payload: map[string]interface{}{"chatId": cid, "messageId": mid, "reactionInfo": map[string]interface{}{"yourReaction": "+"}}})
	pkt.Cmd = 1
	dispatchOpcode(ctx, u, pkt)
	pkt.Cmd = 0
	for k, v := range map[string]interface{}{
		"sender": int64(1), "status": "DELETED", "event": "pin", "updateTime": int64(9), "id": mid - 1, "chatId": int64(-55),
		"attaches": []interface{}{map[string]interface{}{"_type": "CONTROL", "event": "add"}},
	} {
		old := msg[k]
		msg[k] = v
		dispatchOpcode(ctx, u, pkt)
		msg[k] = old
	}
	u.PortalIgnored[cid] = true
	dispatchOpcode(ctx, u, pkt)
	u.PortalIgnored[cid] = false
	for _, kind := range []string{"GROUP", "CHANNEL", "BROADCAST", "CHAT", "BOT", "SAVED"} {
		u.PortalChatTypes[cid] = kind
		dispatchOpcode(ctx, u, pkt)
	}
	u.PortalChatTypes[cid] = "DIALOG"
	for _, other := range []int64{0, 1, -cid, cid + 1, MaxSystemBotUserID} {
		payload["chatId"] = other
		dispatchOpcode(ctx, u, pkt)
	}
	payload["chatId"] = cid
	if len(rec.rooms) != 0 || len(rec.registrations) != 0 || rec.messages != 0 {
		t.Fatalf("unexpected effects: %+v", rec)
	}
	dispatchOpcode(ctx, u, pkt)
	dispatchOpcode(ctx, u, pkt)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.rooms) != 1 || u.GetPortalRoom(cid) == "" || strings.Join(rec.registrations, ",") != "maxbot,max_6101" || rec.messages != 1 {
		t.Fatalf("rooms %v registrations %v messages %d", rec.rooms, rec.registrations, rec.messages)
	}
}

func TestIncomingDMIsolation(t *testing.T) {
	alice, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, AutoCreateDMsOnMessage: true})
	bob := NewUser(&DBUser{MXID: "@bob:example.test", MaxViewerID: 2, IsAuthed: true}, nil)
	const peer int64 = 7000
	aliceChat, bobChat := peer^alice.MaxViewerID, peer^bob.MaxViewerID
	alice.PortalIgnored[aliceChat] = true
	payload := map[string]interface{}{"message": map[string]interface{}{"sender": peer, "id": int64(100), "attaches": []interface{}{map[string]interface{}{"_type": "PHOTO"}}}}
	if alice.canOpenIncomingDM(aliceChat, payload) || !bob.canOpenIncomingDM(bobChat, payload) || bob.canOpenIncomingDM(aliceChat, payload) {
		t.Fatal("dialog policy leaked across receivers")
	}
	processAuthPayload(context.Background(), as, bob, map[string]interface{}{"contacts": []interface{}{map[string]interface{}{"id": peer, "options": []interface{}{"BOT"}}}})
	if bob.canOpenIncomingDM(bobChat, payload) {
		t.Fatal("service contact allowed to auto-create a DM")
	}
}

package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/appservice"
)

type testMatrixRecorder struct {
	mu            sync.Mutex
	registrations []string
	rooms         []string
	messages      int
}

func (m *testMatrixRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	case strings.Contains(r.URL.Path, "/send/m.room.message/"):
		m.messages++
		fmt.Fprintf(w, `{"event_id":"$test%d"}`, m.messages)
	default:
		fmt.Fprint(w, `{}`)
	}
}

func setupPortalPolicyTest(t *testing.T, syncCfg SyncConfig) (*User, *testMatrixRecorder) {
	t.Helper()
	resetContactTestCaches(t)
	rec := &testMatrixRecorder{}
	srv := httptest.NewServer(rec)
	oldAS, oldCfg, oldDB := as, AppConfig, globalDB
	globalDB = nil
	t.Cleanup(func() {
		srv.Close()
		as, AppConfig, globalDB = oldAS, oldCfg, oldDB
		ghostIntents.Clear()
		ghostDisplayNames.Clear()
		ghostRoomMembership.Clear()
		ghostPresenceCache.Clear()
		chatToUserID.Clear()
	})
	var err error
	as, err = appservice.CreateFull(appservice.CreateOpts{
		HomeserverDomain: "example.test",
		HomeserverURL:    srv.URL,
		Registration: &appservice.Registration{
			ID:              "max",
			SenderLocalpart: "maxbot",
			AppToken:        "dummy",
			ServerToken:     "dummy2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	AppConfig = Config{Sync: syncCfg}
	u := NewUser(&DBUser{MXID: "@alice:example.test", MaxViewerID: 10, IsAuthed: true, SpaceRoomID: "!space:example.test"}, nil)
	return u, rec
}

func TestRebuildChatListIndexIncludesDirectAndDeterministicSort(t *testing.T) {
	u, _ := setupPortalPolicyTest(t, SyncConfig{})
	u.PortalTitles[-100] = "Work"
	u.PortalChatTypes[-100] = "GROUP"
	u.PortalTitles[200] = "Same"
	u.PortalChatTypes[200] = "DIALOG"
	u.PortalTitles[150] = "Same"
	u.PortalChatTypes[150] = "DIALOG"
	u.PortalTitles[300] = "Helper Bot"
	u.PortalChatTypes[300] = "BOT"

	u.RebuildChatListIndex()
	want := []int64{-100, 150, 200, 300}
	if len(u.ChatListIndex) != len(want) {
		t.Fatalf("ChatListIndex = %v, want %v", u.ChatListIndex, want)
	}
	for i := range want {
		if u.ChatListIndex[i] != want[i] {
			t.Fatalf("ChatListIndex[%d] = %d, want %d (full: %v)", i, u.ChatListIndex[i], want[i], u.ChatListIndex)
		}
	}
}

func TestAuthExtractsViewerIDBeforeDerivingDialogs(t *testing.T) {
	u, rec := setupPortalPolicyTest(t, SyncConfig{CreateDMs: false, CreateGroups: false, CreateChannels: false})
	u.MaxViewerID = 0
	const viewer int64 = 100
	const peer int64 = 250
	dialogID := viewer ^ peer

	pkt := &maxgo.Packet{
		Cmd:    1,
		Opcode: maxgo.OpcodeLoginToken,
		Payload: map[string]interface{}{
			"profile": map[string]interface{}{"id": viewer},
			"contacts": []interface{}{
				map[string]interface{}{"id": peer, "firstName": "Alice"},
			},
			"chats": []interface{}{
				map[string]interface{}{"id": dialogID, "type": "DIALOG"},
				map[string]interface{}{
					"id":           int64(-500),
					"type":         "GROUP",
					"title":        "Big Group",
					"participants": map[string]interface{}{"901": int64(1), "902": int64(1)},
				},
			},
		},
	}

	pending, ok := handleOpcodeAuthPayload(context.Background(), u, pkt)
	if !ok {
		t.Fatal("expected auth payload to be accepted")
	}
	if len(pending) != 0 {
		t.Fatalf("expected no pending member lookups for unlinked group, got %v", pending)
	}
	if u.MaxViewerID != viewer {
		t.Fatalf("MaxViewerID = %d, want %d", u.MaxViewerID, viewer)
	}
	gotPeer, ok := u.ChatToUserID.Load(dialogID)
	if !ok || gotPeer != peer {
		t.Fatalf("dialog %d mapped to %v (ok=%v), want %d", dialogID, gotPeer, ok, peer)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.registrations) != 0 || len(rec.rooms) != 0 {
		t.Fatalf("unexpected registrations=%v rooms=%v during passive login", rec.registrations, rec.rooms)
	}
}

func TestUnlinkedGroupsChannelsAndReactionsDoNotAutoCreateRooms(t *testing.T) {
	u, rec := setupPortalPolicyTest(t, SyncConfig{CreateDMs: false, CreateGroups: false, CreateChannels: false})
	ctx := context.Background()

	u.PortalChatTypes[-55] = "GROUP"
	u.PortalTitles[-55] = "Work Group"
	u.PortalChatTypes[-66] = "CHANNEL"
	u.PortalTitles[-66] = "News Channel"

	// Messages in unlinked group and channel must not create rooms.
	for _, cid := range []int64{-55, -66} {
		handleOpcodeMessage(ctx, u, &maxgo.Packet{
			Opcode: maxgo.OpcodeRecvMessage,
			Payload: map[string]interface{}{
				"chatId":  cid,
				"message": map[string]interface{}{"sender": int64(777), "id": int64(1001), "text": "hello"},
			},
		})
	}
	// A membership notice must not bypass disabled group creation.
	for _, ev := range []string{"new", "add"} {
		handleOpcodeMessage(ctx, u, &maxgo.Packet{Opcode: maxgo.OpcodeRecvMessage, Payload: map[string]any{
			"chatId": int64(-55),
			"message": map[string]any{"sender": int64(777), "id": int64(1002),
				"attaches": []any{map[string]any{"_type": "CONTROL", "event": ev, "title": "Work Group"}}},
		}})
	}
	// Reactions in unlinked chats (including DMs) must not create rooms.
	for _, cid := range []int64{-55, -66, 88} {
		handleOpcodeReaction(ctx, u, &maxgo.Packet{
			Opcode: maxgo.OpcodeNotifReaction,
			Payload: map[string]interface{}{
				"chatId":       cid,
				"messageId":    int64(1001),
				"senderId":     int64(777),
				"reactionInfo": map[string]interface{}{"yourReaction": "+"},
			},
		})
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.rooms) != 0 {
		t.Fatalf("expected no auto-created rooms, got %v", rec.rooms)
	}
}

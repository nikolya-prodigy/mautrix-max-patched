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

// Count observable Matrix side effects, including registration without a portal.
type matrixRecorder struct {
	mu            sync.Mutex
	registrations []string
	rooms         []string
	messages      int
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
	oldAS, oldCfg := as, AppConfig
	t.Cleanup(func() {
		server.Close()
		as, AppConfig = oldAS, oldCfg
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

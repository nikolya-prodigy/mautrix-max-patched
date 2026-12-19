package bridge

import (
	"context"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGroupSenderLimit(t *testing.T) {
	db := initTestDB(t)
	checkSenderLimit(t, db)
}
func checkSenderLimit(t *testing.T, db *Database) {
	old := AppConfig
	t.Cleanup(func() { AppConfig = old })
	n := 3
	AppConfig = Config{Sync: SyncConfig{ManualPortals: true, GroupSenderLimit: &n}}
	ctx := context.Background()
	makeUser := func(mxid id.UserID, room id.RoomID) *User {
		u := NewUser(&DBUser{MXID: mxid, MaxViewerID: 1}, db)
		u.PortalRooms[-77] = room
		u.PortalChatTypes[-77] = "GROUP"
		u.SavePortal(-77)
		t.Cleanup(func() { DeleteRoomChatIDMapping(room) })
		return u
	}
	const room = "!a:example.test"
	alice := makeUser("@alice:example.test", room)
	if !alice.reserveGroupSender(ctx, -77, 100, room) {
		t.Fatal("first sender rejected")
	}
	var wg sync.WaitGroup
	var added atomic.Int64
	for uid := int64(101); uid <= 125; uid++ {
		wg.Go(func() {
			if alice.reserveGroupSender(ctx, -77, uid, room) {
				added.Add(1)
			}
		})
	}
	wg.Wait()
	if added.Load() > 2 {
		t.Fatalf("quota exceeded: %d", added.Load())
	}
	for uid := int64(200); uid < 202; uid++ {
		alice.reserveGroupSender(ctx, -77, uid, room)
	}
	again := makeUser(alice.MXID, "!reopened:example.test")
	if !again.reserveGroupSender(ctx, -77, 100, "!reopened:example.test") || again.reserveGroupSender(ctx, -77, 400, "!reopened:example.test") {
		t.Fatal("quota reset across reopening")
	}
	bob := makeUser("@bob:example.test", "!b:example.test")
	if !bob.reserveGroupSender(ctx, -77, 400, "!b:example.test") {
		t.Fatal("quota leaked across receivers")
	}
	n = 0
	if bob.reserveGroupSender(ctx, -77, 400, "!b:example.test") {
		t.Fatal("zero must always relay")
	}
	m := map[string]any{"body": "body", "formatted_body": "text", "m.new_content": map[string]any{"body": "edit"}}
	bob.rememberPrivateContact(400, "<name>", "")
	addRelayAuthor(relayAuthor(ctx, bob, 400, false), event.EventMessage, m)
	if m["formatted_body"] != "<b>[&lt;name&gt; (MAX 400)] </b>text" || m["m.new_content"].(map[string]any)["body"] != "[<name> (MAX 400)] edit" {
		t.Fatal(m)
	}
}

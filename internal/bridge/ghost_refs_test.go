package bridge

import (
	"context"
	"reflect"
	"testing"

	"github.com/papaklim/mautrix-max/internal/cleanup"
	"maunium.net/go/mautrix/id"
)

func TestSharedGhostProtection(t *testing.T) {
	db := initTestDB(t)
	checkGhostReferences(t, db)
}

func checkGhostReferences(t *testing.T, db *Database) {
	orig := AppConfig
	t.Cleanup(func() { AppConfig = orig })
	AppConfig = Config{Sync: SyncConfig{TrackGhostUsage: true, ManualPortals: true}}
	ctx := context.Background()
	candidates := func() ([]cleanup.Candidate, error) {
		tx, err := db.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return cleanup.Candidates(ctx, tx)
	}
	expect := func(want ...cleanup.Candidate) {
		t.Helper()
		got, err := candidates()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("candidates %+v, want %+v, error %v", got, want, err)
		}
	}
	login := func(mxid id.UserID, viewer int64) *User {
		row := &DBUser{MXID: mxid, MaxViewerID: viewer, IsAuthed: true}
		if err := db.SaveUser(row); err != nil {
			t.Fatal(err)
		}
		return NewUser(row, db)
	}
	alice := login("@alice:example.test", 10)
	bob := login("@bob:example.test", 20)
	processAuthPayload(ctx, as, alice, map[string]interface{}{"contacts": []interface{}{}})
	if _, err := candidates(); err == nil {
		t.Fatal("missing second login snapshot was ignored")
	}

	contacts := []interface{}{map[string]interface{}{"id": int64(100)}}
	for i := 0; i < 230; i++ {
		contacts = append(contacts, map[string]interface{}{"id": int64(i + 3000)})
	}
	processAuthPayload(ctx, as, bob, map[string]interface{}{"contacts": contacts})
	// A partial refresh cannot remove a previous reference.
	processAuthPayload(ctx, as, bob, map[string]interface{}{"contacts": []interface{}{}})
	bob.recordContactRefs([]interface{}{map[string]interface{}{"id": int64(105)}}, 0)
	save := func(p *DBPortal) {
		t.Helper()
		if err := db.SavePortal(p); err != nil {
			t.Fatal(err)
		}
	}
	const room = "!group:example.test"
	group := &DBPortal{ChatID: -77, ReceiverMXID: alice.MXID, RoomID: room, ChatType: "GROUP"}
	save(group)
	for _, uid := range []int64{10, 20, 100, 101, 102, 103, 104, 105, 3229, MaxSystemBotUserID} {
		db.recordGhostJoin(uid, room)
	}
	save(&DBPortal{ChatID: 20 ^ 101, ReceiverMXID: bob.MXID, ChatType: "DIALOG", RoomID: "!dm:example.test"})
	save(&DBPortal{ChatID: 20 ^ 102, ReceiverMXID: bob.MXID, ChatType: "DIALOG"})
	save(&DBPortal{ChatID: -88, ReceiverMXID: bob.MXID, ChatType: "GROUP", RoomID: "!other:example.test"})
	db.recordGhostJoin(103, "!other:example.test")
	expect()
	group.Ignored = true
	save(group)
	expect()
	group.RoomID = ""
	save(group)
	shared := &DBPortal{ChatID: -77, ReceiverMXID: bob.MXID, ChatType: "GROUP", RoomID: "!shared:example.test"}
	save(shared)
	expect() // Same MAX group still active under another login.
	shared.RoomID = ""
	save(shared)
	// 104 is the only sender unique to Alice's detached group.
	expect(cleanup.Candidate{UID: 104, Room: room})
	group.Ignored = false
	group.RoomID = "!reopened:example.test"
	save(group)
	expect()
	group.Ignored = true
	group.RoomID = ""
	save(group)
	bob.recordContactRefs([]interface{}{map[string]interface{}{"id": "invalid"}}, 20)
	if _, err := candidates(); err == nil {
		t.Fatal("an incomplete contact snapshot must block cleanup")
	}
	bob.recordContactRefs([]interface{}{map[string]interface{}{"id": int64(104)}}, 20)
	expect()
}

func TestGhostJoinAndHide(t *testing.T) {
	_, _ = setupSyncPolicyTest(t, SyncConfig{TrackGhostUsage: true, ManualPortals: true})
	db := initTestDB(t)
	oldManager := globalUserManager
	t.Cleanup(func() { globalUserManager = oldManager })
	manager := NewUserManager(db)
	u := manager.GetUserByMXID("@alice:example.test", true)
	u.MaxViewerID = 10
	u.IsAuthed = true
	if err := u.SaveToDB(); err != nil {
		t.Fatal(err)
	}
	u.recordContactRefs(nil, u.MaxViewerID)
	const cid = -77
	const room = "!group:example.test"
	u.PortalRooms[cid] = room
	u.PortalChatTypes[cid] = "GROUP"
	u.SavePortal(cid)
	ctx := context.Background()
	contactNames.Store(int64(4444), "Test")
	ensureGhostInRoom(ctx, getGhostIntent(ctx, 4444), room)
	u.PortalIgnored[cid] = true
	u.SavePortal(cid)
	cleanSinglePortalRoom(ctx, room, cid, true)
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := cleanup.Candidates(ctx, tx)
	if err != nil || len(got) != 1 || got[0].UID != 4444 || got[0].Room != room {
		t.Fatalf("unexpected candidates %+v, %v", got, err)
	}
}

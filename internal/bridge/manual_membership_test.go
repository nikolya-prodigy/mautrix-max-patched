package bridge

import (
	"context"
	"maps"
	"testing"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestManualLeaveIsLocalAndReceiverScoped(t *testing.T) {
	setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, AutoCreateDMsOnMessage: true})
	db := initTestDB(t)
	old := globalUserManager
	t.Cleanup(func() { globalUserManager = old })
	um := NewUserManager(db)
	alice := um.GetUserByMXID("@alice:example.test", true)
	bob := um.GetUserByMXID("@bob:example.test", true)
	const group id.RoomID = "!group:example.test"
	const dm id.RoomID = "!dm:example.test"
	const other id.RoomID = "!other:example.test"
	t.Cleanup(func() {
		for _, room := range []id.RoomID{group, dm, other} {
			DeleteRoomChatIDMapping(room)
		}
	})
	alice.PortalRooms[-123] = group
	alice.PortalRooms[123] = dm
	alice.SavePortal(-123)
	alice.SavePortal(123)
	bob.PortalRooms[-123] = other
	bob.SavePortal(-123)
	leave := func(room id.RoomID, actor, target id.UserID) {
		key := string(target)
		evt := &event.Event{Type: event.StateMember, RoomID: room, Sender: actor, StateKey: &key, Content: event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipLeave}}}
		if !handleMatrixMembership(context.Background(), evt) {
			t.Fatal("unhandled membership")
		}
	}
	leave(group, alice.MXID, bob.MXID)
	leave(group, alice.MXID, getGhostMXID(999))
	if alice.GetPortalRoom(-123) != group || bob.GetPortalRoom(-123) != other {
		t.Fatal("another member leaving detached a portal")
	}
	leave(group, alice.MXID, alice.MXID)
	if alice.GetPortalRoom(123) != dm {
		t.Fatal("unrelated DM detached")
	}
	leave(dm, alice.MXID, alice.MXID)
	reloaded := NewUser(&DBUser{MXID: alice.MXID}, db)
	for _, cid := range []int64{-123, 123} {
		if !reloaded.PortalIgnored[cid] || reloaded.PortalRooms[cid] != "" {
			t.Fatalf("missing hidden portal %d after restart", cid)
		}
	}
	if bob.GetPortalRoom(-123) != other {
		t.Fatal("other receiver affected")
	}
}

func TestPortalCreatorLevel(t *testing.T) {
	const bot, owner = "@maxbot:example.test", "@alice:example.test"
	for _, version := range []id.RoomVersion{"", "11", "12"} {
		users := initialPortalUsers(version, bot, owner, 50)
		_, explicit := users[bot]
		if users[owner] != 50 || explicit != (version != "12") || (explicit && users[bot] != 100) {
			t.Fatalf("v%s: %+v", version, users)
		}
	}
}

func TestRequireUniqueOwner(t *testing.T) {
	db := initTestDB(t)
	ctx := context.Background()
	const room = "!control:example.test"
	const alice = "@alice:example.test"
	if _, err := db.uniqueRoomOwner(ctx, room); err == nil {
		t.Fatal("unbound room accepted")
	}
	if err := db.SaveUser(&DBUser{MXID: alice, ControlRoomID: room}); err != nil {
		t.Fatal(err)
	}
	if owner, err := db.uniqueRoomOwner(ctx, room); err != nil || owner != alice {
		t.Fatalf("owner %s: %v", owner, err)
	}
	if err := db.SavePortal(&DBPortal{ChatID: 42, ReceiverMXID: "@bob:example.test", RoomID: room}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.uniqueRoomOwner(ctx, room); err == nil {
		t.Fatal("conflicting portal accepted")
	}
}

func TestManualModeAvoidsSynapseAdminAccess(t *testing.T) {
	setupSyncPolicyTest(t, SyncConfig{ManualPortals: true})
	t.Setenv("SYNAPSE_ADMIN_TOKEN", "unused")
	AppConfig.Bridge.Database = "postgres://localhost/mautrix_max_db"
	if getSynapseAdminToken() != "" || getSynapseDB() != nil {
		t.Fatal("manual portals must not use Synapse admin credentials or its private tables")
	}
}

func TestGrantPortalModerator(t *testing.T) {
	const bot, owner = "@maxbot:example.test", "@alice:example.test"
	for _, tc := range []struct {
		name       string
		version    id.RoomVersion
		creator    id.UserID
		additional []id.UserID
		users      map[id.UserID]int
		wantChange bool
	}{
		{"v12 creator", "12", bot, nil, nil, true},
		{"v12 additional creator", "12", bot, []id.UserID{owner}, nil, false},
		{"already moderator", "12", bot, nil, map[id.UserID]int{owner: 50}, false},
		{"preserve admin", "12", bot, nil, map[id.UserID]int{owner: 100}, false},
		{"v11 explicit bot", "11", bot, nil, map[id.UserID]int{bot: 100}, true},
		{"v11 no authority", "11", bot, nil, nil, false},
		{"unrelated room", "12", "@other:example.test", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pl := &event.PowerLevelsEventContent{Users: tc.users, CreateEvent: &event.Event{
				Sender: tc.creator, Content: event.Content{Parsed: &event.CreateEventContent{RoomVersion: tc.version, AdditionalCreators: tc.additional}},
			}}
			original := pl.Clone()
			if grantPortalModerator(pl, bot, owner) != tc.wantChange {
				t.Fatalf("unexpected change: %v", pl.Users)
			}
			if tc.wantChange {
				original.SetUserLevel(owner, 50)
			}
			if !maps.Equal(pl.Users, original.Users) {
				t.Fatalf("got %v, want %v", pl.Users, original.Users)
			}
			if grantPortalModerator(pl, bot, owner) {
				t.Fatal("repeated update")
			}
		})
	}
}

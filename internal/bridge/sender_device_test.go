package bridge

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Optional real-homeserver check, restricted to a disposable loopback Synapse.
func TestLocalSignedSender(t *testing.T) {
	path := os.Getenv("MAX_LOCAL_SYNAPSE")
	if path == "" {
		t.Skip("requires disposable Synapse")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	must(err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "http://127.0.0.1:") {
		t.Fatal("expected local fixture")
	}
	ctx := t.Context()
	service, err := appservice.CreateFull(appservice.CreateOpts{HomeserverDomain: "example.test", HomeserverURL: lines[0], Registration: &appservice.Registration{ID: "max", SenderLocalpart: "maxbot", AppToken: lines[1], ServerToken: "unused"}})
	must(err)
	ghost := id.UserID(fmt.Sprintf("@max_%d:example.test", time.Now().UnixNano()))
	viewer := id.UserID(fmt.Sprintf("@max_%d:example.test", time.Now().UnixNano()+1))
	must(service.Intent(ghost).EnsureRegistered(ctx))
	must(service.Intent(viewer).EnsureRegistered(ctx))
	db := initTestDB(t)
	wrapper, err := dbutil.NewWithDB(db.db, "sqlite3")
	must(err)
	base := crypto.NewSQLCryptoStore(wrapper, dbutil.ZeroLogger(zerolog.Nop()), "bot", "BOT", []byte("local-test-only"))
	must(base.DB.Upgrade(ctx))
	state := mautrix.NewMemoryStateStore().(crypto.StateStore)
	open := func() *senderDevice {
		d, err := openSenderDevice(ctx, service.NewMautrixClient(ghost), base, state, id.TrustStateUnset)
		must(err)
		return d
	}
	first := open()
	otherDB := initTestDB(t)
	otherWrapper, err := dbutil.NewWithDB(otherDB.db, "sqlite3")
	must(err)
	empty := crypto.NewSQLCryptoStore(otherWrapper, dbutil.ZeroLogger(zerolog.Nop()), "bot", "BOT", []byte("fresh-test"))
	must(empty.DB.Upgrade(ctx))
	if _, err = openSenderDevice(ctx, service.NewMautrixClient(ghost), empty, state, id.TrustStateUnset); err == nil {
		t.Fatal("replaced existing identity without local state")
	}
	d := open()
	if d.machine.OwnIdentity().IdentityKey != first.machine.OwnIdentity().IdentityKey {
		t.Fatal("device changed on restart")
	}
	cli, err := mautrix.NewClient(lines[0], viewer, lines[1])
	must(err)
	_, err = cli.Login(ctx, &mautrix.ReqLogin{Type: mautrix.AuthTypeAppservice, Identifier: mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: string(viewer)}, DeviceID: "TEST", StoreCredentials: true})
	must(err)
	recv := crypto.NewOlmMachine(cli, nil, crypto.NewMemoryStore(nil), state)
	must(recv.Load(ctx))
	must(recv.ShareKeys(ctx, 0))
	const room id.RoomID = "!test:example.test"
	enc, err := d.encrypt(ctx, room, viewer, event.EventMessage, event.MessageEventContent{MsgType: event.MsgText, Body: "test"})
	must(err)
	sync, err := cli.SyncRequest(ctx, 0, "", "", false, "")
	must(err)
	recv.ProcessSyncResponse(ctx, sync, "")
	result, err := recv.DecryptMegolmEvent(ctx, &event.Event{Sender: ghost, RoomID: room, ID: "$test", Type: event.EventEncrypted, Content: event.Content{Parsed: enc}})
	must(err)
	if result.Content.Raw["body"] != "test" {
		t.Fatal("incorrect body")
	}

	again, err := d.encrypt(ctx, room, viewer, event.EventMessage, event.MessageEventContent{MsgType: event.MsgText, Body: "again"})
	must(err)
	if again.SessionID != enc.SessionID {
		t.Fatal("rotated despite unchanged recipients")
	}
	after := open()
	fresh, err := after.encrypt(ctx, room, viewer, event.EventMessage, event.MessageEventContent{MsgType: event.MsgText, Body: "restart"})
	must(err)
	if fresh.SessionID == enc.SessionID {
		t.Fatal("missing rotation after restart")
	}
	sync2, err := cli.SyncRequest(ctx, 0, sync.NextBatch, "", false, "")
	must(err)
	recv.ProcessSyncResponse(ctx, sync2, sync.NextBatch)
	reopened, err := recv.DecryptMegolmEvent(ctx, &event.Event{Sender: ghost, RoomID: room, ID: "$after", Type: event.EventEncrypted, Content: event.Content{Parsed: fresh}})
	must(err)
	if reopened.Content.Raw["body"] != "restart" {
		t.Fatal("failed after restart")
	}
}

func TestSignedSenderScope(t *testing.T) {
	cfg := EncryptionConfig{Require: true, SignedSenderRoom: "!a:test", SignedSenderOwner: "@alice:test"}
	if !cfg.signedRoom("!a:test", "@alice:test") || cfg.signedRoom("!a:test", "@bob:test") || cfg.signedRoom("!b:test", "@alice:test") || (EncryptionConfig{}).signedRoom("", "") {
		t.Fatal("incorrect sender scope")
	}
	cfg.Require = false
	if cfg.signedRoom("!a:test", "@alice:test") {
		t.Fatal("requires encryption")
	}
}

func TestSignedSenderConfigReload(t *testing.T) {
	old, previous := AppConfig, configPath
	t.Cleanup(func() { AppConfig, configPath = old, previous })
	AppConfig = Config{}
	path := t.TempDir() + "/config.yaml"
	load := func(scope string) error {
		data := "sync: {manual_portals: true, encrypted_ghosts: true, isolate_contacts: true, track_ghost_usage: true, group_sender_limit: 20}\nbridge:\n  encryption:\n    require: true\n    default: true\n    allow: true\n" + scope
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(path)
	}
	const owner = "    signed_sender_owner: '@alice:test'\n"
	const room = "    signed_sender_room: '!a:test'\n"
	const dms = "    signed_sender_dms: true\n"
	const groups = "    signed_sender_groups: true\n"
	for _, input := range []string{owner, room, dms, groups, owner + groups + room, owner + groups + "    allow_key_sharing: true\n", owner + room + dms, owner + room + "    allow_key_sharing: true\n"} {
		if load(input) == nil {
			t.Fatal("invalid scope accepted")
		}
	}
	if err := load(groups + owner); err != nil || !AppConfig.Bridge.Encryption.SignedSenderGroups || AppConfig.Bridge.Encryption.SignedSenderDMs {
		t.Fatal("group-only scope", err)
	}
	if err := load(groups + dms + owner); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(""); err != nil {
		t.Fatal(err)
	}
	AppConfig = Config{}
	if err := ReloadConfig(); err != nil || !AppConfig.Bridge.Encryption.SignedSenderGroups || !AppConfig.Bridge.Encryption.SignedSenderDMs {
		t.Fatal("lost combined scope", err)
	}
	if err := load(dms + owner); err != nil || AppConfig.Bridge.Encryption.SignedSenderGroups {
		t.Fatal(err)
	}
	if err := load(room + owner); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(""); err != nil {
		t.Fatal(err)
	}
	AppConfig = Config{}
	if err := ReloadConfig(); err != nil || !AppConfig.Bridge.Encryption.signedRoom("!a:test", "@alice:test") {
		t.Fatal("scope lost on save")
	}
	if err := load(""); err != nil || AppConfig.Bridge.Encryption.signedRoom("!a:test", "@alice:test") {
		t.Fatal("removed scope still enabled")
	}
}

func TestSignedContactScope(t *testing.T) {
	cfg := EncryptionConfig{Require: true, SignedSenderDMs: true, SignedSenderOwner: "@alice:test"}
	const contact id.UserID = "@max_22:test"
	const owner id.UserID = "@alice:test"
	for _, tc := range []struct {
		room id.RoomID
		user id.UserID
		dm   bool
		want bool
	}{
		{"!dm:test", owner, true, true},
		{"!group:test", owner, false, false},
		{"!other:test", "@bob:test", true, false},
	} {
		key := portalSender{tc.room, contact}
		senderProfiles.Store(key, portalProfile{owner: tc.user, direct: tc.dm})
		if cfg.signedContact(tc.room, tc.user, contact) != tc.want || cfg.signedContact(tc.room, tc.user, "@max_23:test") {
			t.Error("wrong signed sender scope")
		}
		senderProfiles.Delete(key)
		if cfg.signedContact(tc.room, tc.user, contact) {
			t.Error("missing sender binding accepted")
		}
	}
}

func TestSignedGroupSenderBinding(t *testing.T) {
	ctx := t.Context()
	limit := 1
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, EncryptedGhosts: true, TrackGhostUsage: true, IsolateContacts: true, GroupSenderLimit: &limit})
	u.DB = initTestDB(t)
	globalDB = u.DB
	cfg := EncryptionConfig{Require: true, Allow: true, SignedSenderGroups: true, SignedSenderOwner: string(u.MXID)}
	AppConfig.Bridge.Encryption = cfg
	const room id.RoomID = "!group:example.test"
	const dm id.RoomID = "!direct:example.test"
	const uid int64 = 701
	ghost := getGhostMXID(uid)
	groupKey := portalSender{room, ghost}
	dmKey := portalSender{dm, ghost}
	t.Cleanup(func() {
		senderProfiles.Delete(groupKey)
		senderProfiles.Delete(dmKey)
		DeleteRoomChatIDMapping(room)
		DeleteRoomChatIDMapping(dm)
	})
	if err := u.DB.SaveUser(&DBUser{MXID: u.MXID, IsAuthed: true, MaxViewerID: u.MaxViewerID}); err != nil {
		t.Fatal(err)
	}
	u.PortalRooms[-7], u.PortalChatTypes[-7] = room, "GROUP"
	u.PortalRooms[700], u.PortalChatTypes[700] = dm, "DIALOG"
	u.SavePortal(-7)
	u.SavePortal(700)
	senderProfiles.Store(groupKey, portalProfile{owner: u.MXID})
	senderProfiles.Store(dmKey, portalProfile{owner: u.MXID, direct: true})
	if !cfg.signedContact(room, u.MXID, ghost) || cfg.signedContact(dm, u.MXID, ghost) || cfg.signedContact(room, "@bob:example.test", ghost) {
		t.Fatal("group scope crossed a room or owner")
	}
	if got, err := cfg.ownerOnlyPortal(ctx, room, u.MXID); !got || err != nil {
		t.Fatal("bot would share with ghosts", err)
	}
	if got, err := cfg.ownerOnlyPortal(ctx, dm, u.MXID); got || err != nil {
		t.Fatal("DM scope widened", err)
	}
	cfg.SignedSenderDMs = true
	AppConfig.Bridge.Encryption = cfg
	if !cfg.signedContact(room, u.MXID, ghost) || !cfg.signedContact(dm, u.MXID, ghost) {
		t.Fatal("shared ghost lost a room binding")
	}
	allowed := func(want bool) {
		t.Helper()
		if got := linkedGroupSender(ctx, room, u.MXID, ghost); got != want {
			t.Fatalf("authorized=%v expected=%v", got, want)
		}
	}
	allowed(false)
	if ok, _ := u.claimGroupSender(ctx, -7, uid, room); !ok {
		t.Fatal("initial slot")
	}
	allowed(false) // a reservation alone is not a join
	u.DB.recordGhostJoin(uid, room)
	allowed(true)
	if ok, _ := u.claimGroupSender(ctx, -7, uid+1, room); ok {
		t.Fatal("exceeded group limit")
	}
	u.DB.recordGhostJoin(uid+1, room)
	if linkedGroupSender(ctx, room, u.MXID, getGhostMXID(uid+1)) || linkedGroupSender(ctx, dm, u.MXID, ghost) || linkedGroupSender(ctx, room, "@bob:example.test", ghost) || linkedGroupSender(ctx, room, u.MXID, "@max_701:elsewhere") {
		t.Fatal("unapproved sender")
	}
	for _, kind := range []string{"CHANNEL", "BROADCAST", "DIALOG", "CHAT"} {
		u.PortalChatTypes[-7] = kind
		u.SavePortal(-7)
		allowed(kind == "CHAT")
	}
	if _, err := u.DB.db.Exec(`INSERT INTO max_group_sender_limits(receiver_mxid,viewer_id,chat_id,sender_limit) VALUES($1,$2,-7,0)`, u.MXID, u.MaxViewerID); err != nil {
		t.Fatal(err)
	}
	allowed(false)
	if _, err := u.DB.db.Exec("UPDATE max_group_sender_limits SET sender_limit=-1"); err != nil {
		t.Fatal(err)
	}
	allowed(true)
	u.PortalIgnored[-7] = true
	u.SavePortal(-7)
	allowed(false)
	if got, err := cfg.ownerOnlyPortal(ctx, room, u.MXID); got || err != nil {
		t.Fatal("ignored room still active", err)
	}
}

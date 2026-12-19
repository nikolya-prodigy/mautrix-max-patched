package bridge

import (
	"context"
	"testing"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

func TestPrivateContactsAcrossReceivers(t *testing.T) {
	alice, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true})
	db := initTestDB(t)
	alice.DB = db
	bob := NewUser(&DBUser{MXID: "@bob:example.test", MaxViewerID: 2, IsAuthed: true}, db)
	const uid int64 = 7000
	ctx := context.Background()
	if err := db.SaveContact(uid, "Global", "https://example.test/global"); err != nil {
		t.Fatal(err)
	}
	contactNames.Store(uid, "Global")
	ghostAvatars.Store(uid, "https://example.test/global")
	for _, u := range []*User{alice, bob} {
		if name, av := resolveContactProfileForUser(ctx, u, uid); name != "" || av != "" {
			t.Fatal("used unscoped contact")
		}
		label := u.MXID.Localpart()
		processAuthPayload(ctx, as, u, map[string]interface{}{"contacts": []interface{}{map[string]interface{}{"id": uid, "firstName": label, "baseUrl": "https://example.test/" + label}}, "chats": []interface{}{map[string]interface{}{"id": uid ^ u.MaxViewerID, "type": "DIALOG"}}})
	}
	setUserPendingSearch(alice, &PendingSearchResult{ContactName: "private"})
	t.Cleanup(func() { clearUserPendingSearch(alice) })
	if getUserPendingSearch(bob) != nil {
		t.Fatal("search confirmation crossed accounts")
	}
	handleOpcodeContactUpdate(ctx, alice, &maxgo.Packet{Payload: map[string]interface{}{"contact": map[string]interface{}{"id": uid, "firstName": "Updated"}}})
	for _, u := range []*User{alice, bob} {
		cid := uid ^ u.MaxViewerID
		want := u.MXID.Localpart()
		av := "https://example.test/" + want
		if u == alice {
			want = "Updated"
		}
		got := resolveContactsBatchForUser(ctx, u, []int64{uid})[uid]
		if got.name != want || got.avatarURL != av {
			t.Fatalf("profile for %s: %+v", u.MXID, got)
		}
		for _, session := range []*User{u, NewUser(&DBUser{MXID: u.MXID, MaxViewerID: u.MaxViewerID}, db)} {
			_, direct, _ := getSortedChatEntries(session)
			if len(direct) != 1 || direct[0].title != want || session.privatePortalAvatar(cid) != av {
				t.Fatalf("bad dialog for %s: %+v avatar=%s", session.MXID, direct, session.privatePortalAvatar(cid))
			}
		}
	}
	if name, av, _ := db.GetContact(uid); name != "Global" || av != "https://example.test/global" {
		t.Fatal("modified shared profile")
	}
	getGhostIntent(ctx, uid)
	if name, _ := ghostDisplayNames.Load(uid); name != "MAX 7000" {
		t.Fatalf("shared name %v", name)
	}
}

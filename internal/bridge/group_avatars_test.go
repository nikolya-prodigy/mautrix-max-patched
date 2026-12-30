package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type photoTransport func(*http.Request) (*http.Response, error)

func (f photoTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGroupSenderRoomPhoto(t *testing.T) {
	const room id.RoomID = "!group:example.test"
	const cid int64 = -25
	const uid int64 = 8001
	const photo = "https://i.oneme.ru/i?r=private"
	const mxc = "mxc://example.test/roomphoto"
	limit := 20
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true, EncryptedGhosts: true, TrackGhostUsage: true, GroupSenderLimit: &limit})
	AppConfig.Bridge.Encryption.Require = true
	u.DB = initTestDB(t)
	globalDB = u.DB
	u.PortalRooms[cid], u.PortalChatTypes[cid] = room, "GROUP"
	u.SavePortal(cid)
	u.rememberPrivateContact(uid, "Alias", photo)
	ghost := getGhostMXID(uid)
	senderProfiles.Clear()
	old := senderPhotoClient
	t.Cleanup(func() { senderProfiles.Clear(); senderPhotoClient = old; DeleteRoomChatIDMapping(room) })
	var requests, uploads, invites, joins, registrations atomic.Int32
	var data bytes.Buffer
	png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 320, 480)))
	senderPhotoClient = &http.Client{Transport: photoTransport(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		if r.URL.String() != photo {
			t.Error("wrong source")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data.Bytes()))}, nil
	})}
	ctx := t.Context()
	for _, url := range []string{"http://i.oneme.ru/img", "https://i.oneme.ru.example.test/", "https://name@i.oneme.ru/", "https://127.0.0.1/"} {
		if senderPhoto(ctx, senderPhotoClient, url) != nil {
			t.Fatal("unapproved photo source")
		}
	}
	var present, hasPhoto atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/register"):
			var req struct{ Username string }
			json.NewDecoder(r.Body).Decode(&req)
			if req.Username != "maxbot" {
				registrations.Add(1)
			}
			fmt.Fprintf(w, `{"user_id":"@%s:example.test"}`, req.Username)
		case strings.Contains(path, "/state/m.room.encryption"):
			fmt.Fprint(w, `{"algorithm":"m.megolm.v1.aes-sha2"}`)
		case strings.HasSuffix(path, "/members"):
			members := []id.UserID{u.MXID, as.BotMXID()}
			if present.Load() {
				members = append(members, ghost)
			}
			var chunk []map[string]any
			for _, m := range members {
				c := map[string]string{"membership": "join"}
				if m == ghost {
					c["displayname"] = "Alias"
					if hasPhoto.Load() {
						c["avatar_url"] = mxc
					}
				}
				chunk = append(chunk, map[string]any{"type": "m.room.member", "state_key": m, "room_id": room, "sender": m, "content": c})
			}
			json.NewEncoder(w).Encode(map[string]any{"chunk": chunk})
		case strings.HasSuffix(path, "/upload"):
			uploads.Add(1)
			cfg, err := png.DecodeConfig(r.Body)
			if err != nil || cfg.Width != 256 || cfg.Height != 256 {
				t.Error("wrong thumbnail")
			}
			fmt.Fprint(w, `{"content_uri":"`+mxc+`"}`)
		case strings.HasSuffix(path, "/invite"):
			invites.Add(1)
			fmt.Fprint(w, "{}")
		case strings.Contains(path, "/state/m.room.member/"):
			var c event.MemberEventContent
			json.NewDecoder(r.Body).Decode(&c)
			if r.URL.Query().Get("user_id") != string(ghost) || c.Membership != event.MembershipJoin || c.Displayname != "Alias" || c.AvatarURL != mxc {
				t.Error("missing room profile on join")
			}
			joins.Add(1)
			present.Store(true)
			hasPhoto.Store(true)
			fmt.Fprint(w, `{"event_id":"$profile"}`)
		case strings.Contains(path, "/join/") || strings.HasSuffix(path, "/join"):
			if r.URL.Query().Get("user_id") == string(ghost) {
				t.Error("unexpected bare join")
			}
			fmt.Fprintf(w, `{"room_id":%q}`, room)
		default:
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "Alias") || strings.Contains(string(body), mxc) || strings.Contains(string(body), photo) {
				t.Error("private profile exposed")
			}
			fmt.Fprint(w, "{}")
		}
	}))
	defer server.Close()
	if err := as.SetHomeserverURL(server.URL); err != nil {
		t.Fatal(err)
	}
	as.BotClient().Crypto = testBridgeCrypto{}
	if u.encryptedPortalGhost(ctx, cid, uid, room, false) != nil || requests.Load() != 0 {
		t.Fatal("passive event or disallowed URL fetched photo")
	}
	for range 2 {
		if u.encryptedPortalGhost(ctx, cid, uid, room, true) == nil {
			t.Fatal("no sender")
		}
	}
	if joins.Load() != 1 || uploads.Load() != 1 || invites.Load() != 1 || requests.Load() != 1 {
		t.Fatal("did not join exactly once with photo")
	}
	hasPhoto.Store(false)
	present.Store(false)
	u.refreshJoinedGroupSenders(ctx)
	if joins.Load() != 1 || requests.Load() != 1 {
		t.Fatal("rejoined departed member")
	}
	present.Store(true)
	u.refreshJoinedGroupSenders(ctx)
	u.refreshJoinedGroupSenders(ctx)
	if registrations.Load() != 1 || joins.Load() != 2 || uploads.Load() != 2 || invites.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("backfill: registrations %d joins %d uploads %d invites %d requests %d", registrations.Load(), joins.Load(), uploads.Load(), invites.Load(), requests.Load())
	}
}

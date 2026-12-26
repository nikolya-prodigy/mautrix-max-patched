package bridge

import (
	"context"
	"github.com/gorilla/websocket"
	"maunium.net/go/mautrix/event"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

func testKeyboard() map[string]any {
	return map[string]any{"_type": "INLINE_KEYBOARD", "callbackId": "opaque-id", "keyboard": map[string]any{"buttons": []any{
		[]any{map[string]any{"type": "CALLBACK", "text": "<OK>", "payload": "SecretA"}, map[string]any{"type": "LINK", "text": "Site", "url": "https://example.test/"}},
		[]any{map[string]any{"type": "REQUEST_CONTACT", "text": "Phone"}, map[string]any{"type": "CALLBACK", "text": "Next", "payload": "SecretB"}},
	}}}
}

func TestButtonRendering(t *testing.T) {
	buttons := inlineButtons(testKeyboard())
	m := &botMenu{}
	body := renderButtons(buttons, m)
	if len(m.buttons) != 2 || m.buttons[1].payload != "SecretB" || !strings.Contains(body, "&lt;OK&gt;") || !strings.Contains(body, "https://example.test/") || !strings.Contains(body, "2️⃣") || strings.Contains(body, "Secret") || strings.Contains(body, "opaque-id") {
		t.Fatal("wrong keyboard rendering")
	}
	if strings.Contains(renderButtons(buttons, nil), "!Кнопка") {
		t.Fatal("forwarded menu is interactive")
	}
	if keycapIndex("2⃣") != 2 || keycapIndex("2️⃣") != 2 || keycapIndex("2") != 0 || keycapIndex("👍") != 0 {
		t.Fatal("reaction decoding")
	}
}

func TestButtonMenuRouting(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true})
	ctx := t.Context()
	const room id.RoomID = "!menu:example.test"
	const mid int64 = 901231
	const cid int64 = 6100
	const peer int64 = 6101
	u.PortalRooms[cid] = room
	u.PortalChatTypes[cid] = "BOT"
	u.PortalTitles[cid] = "Test bot"
	u.MaxClient = maxgo.NewClient("ws://localhost", "")
	t.Cleanup(func() {
		botMenus.Clear()
		menuChips.Clear()
		clearRoomMsgMappings(room)
		lastEditedTexts.Delete(mid)
		processedMsgIDs.Delete(string(room) + "_901231")
	})
	if u.buttonMenu(cid, mid, peer, true) != nil || u.buttonMenu(cid, mid, peer+1, false) != nil || u.buttonMenu(-cid, mid, peer, false) != nil {
		t.Fatal("accepted ambiguous button")
	}
	msg := map[string]any{"id": mid, "sender": peer, "text": "Menu", "attaches": []any{testKeyboard()}}
	pkt := &maxgo.Packet{Opcode: maxgo.OpcodeRecvMessage, Payload: map[string]any{"chatId": cid, "message": msg}}
	dispatchOpcode(ctx, u, pkt)
	key := menuKey{room, getEventIDForMaxMsgID(mid, room)}
	menu, ok := botMenus.Load(key)
	if !ok || key.event == "" || len(menu.buttons) != 2 || menu.buttons[0].callbackID != "opaque-id" || rec.messages != 1 {
		t.Fatalf("missing menu %v, messages %d", key, rec.messages)
	}
	if chips, ok := menuChips.Load(key); !ok || len(chips) != 2 || chips[0] == "" || chips[1] == "" {
		t.Fatal("missing numeric reactions")
	}
	if u.menuClient(key, cid, menu) != u.MaxClient {
		t.Fatal("owner rejected")
	}
	if u.menuClient(menuKey{"!other:example.test", key.event}, cid, menu) != nil {
		t.Fatal("cross room press")
	}
	u.PortalIgnored[cid] = true
	if u.menuClient(key, cid, menu) != nil {
		t.Fatal("hidden room")
	}
	u.PortalIgnored[cid] = false
	u.MaxViewerID++
	if u.menuClient(key, cid, menu) != nil {
		t.Fatal("another MAX session")
	}
	u.MaxViewerID--
	msg["status"] = "EDITED"
	msg["text"] = "Done"
	delete(msg, "attaches")
	dispatchOpcode(ctx, u, pkt)
	if _, ok := menuChips.Load(key); ok || rec.redactions != 2 {
		t.Fatal("stale reactions after edit")
	}
	if _, ok := botMenus.Load(key); ok {
		t.Fatal("stale buttons after edit")
	}
}

func TestButtonPressEndToEnd(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true})
	u.DB = initTestDB(t)
	AppConfig.Bridge.Permissions = map[string]string{string(u.MXID): "user"}
	const room id.RoomID = "!bot:example.test"
	const cid int64 = 7000
	const mid int64 = 912321
	u.PortalRooms[cid], u.PortalChatTypes[cid], u.PortalTitles[cid] = room, "BOT", "Example"
	u.SavePortal(cid)
	t.Cleanup(func() {
		botMenus.Clear()
		menuChips.Clear()
		clearRoomMsgMappings(room)
		lastEditedTexts.Delete(mid)
		processedMsgIDs.Delete(string(room) + "_912321")
		DeleteRoomChatIDMapping(room)
	})
	var calls atomic.Int32
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			pkt, err := maxgo.DecodePacket(data)
			if err != nil {
				t.Error(err)
				return
			}
			resp := map[string]any{"ok": true}
			if pkt.Opcode == maxgo.OpcodeSendCallback {
				n := calls.Add(1)
				m, _ := pkt.Payload.(map[string]any)
				if n == 1 && m["payload"] != "SecretB" || n == 2 && m["payload"] != "SecretA" || m["callbackId"] != "opaque-id" {
					t.Error("wrong button")
				}
				resp = map[string]any{"success": true, "message": map[string]any{"id": mid, "sender": cid ^ 1, "chatId": cid, "text": "Changed", "status": "EDITED", "attaches": []any{testKeyboard()}}}
			}
			raw, _ := maxgo.EncodePacket(1, pkt.Seq, pkt.Opcode, resp)
			if conn.WriteMessage(websocket.BinaryMessage, raw) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cli := maxgo.NewClient("ws"+strings.TrimPrefix(srv.URL, "http"), "")
	cli.SetAuth("tok", 1)
	if err := cli.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	u.MaxClient = cli
	dispatchOpcode(ctx, u, &maxgo.Packet{Opcode: maxgo.OpcodeRecvMessage, Payload: map[string]any{"chatId": cid, "message": map[string]any{"id": mid, "sender": cid ^ 1, "text": "Menu", "attaches": []any{testKeyboard()}}}})
	target := getEventIDForMaxMsgID(mid, room)
	evt := &event.Event{ID: "$tap", RoomID: room, Sender: u.MXID}
	if target == "" || !handleButtonReaction(ctx, u, evt, cid, target, "2️⃣") || calls.Load() != 1 {
		t.Fatal("tap failed")
	}
	evt.ID = "$reply"
	evt.Content.Parsed = &event.MessageEventContent{MsgType: event.MsgText, RelatesTo: &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: target}}}
	if !handleButtonCommand(ctx, u, evt, cid, "> excerpt\n\n!Кнопка 1") || calls.Load() != 2 {
		t.Fatal("reply failed")
	}
	if rec.reactions != 2 {
		t.Fatal("duplicated reactions on edit")
	}
	if handleButtonReaction(ctx, u, evt, cid, target, "👍") {
		t.Fatal("ordinary reaction swallowed")
	}
}

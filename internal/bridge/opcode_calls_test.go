package bridge

import (
	"strings"
	"testing"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

func TestIncomingCallRouting(t *testing.T) {
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true, AutoCreateDMsOnMessage: true})
	u.ControlRoomID = "!control:example.test"
	const peer, cid int64 = 7101, 7100
	u.PortalChatTypes[cid] = "DIALOG"
	u.PortalTitles[cid] = "Личное имя"
	u.PortalRooms[-cid] = "!group:example.test"
	contactNames.Store(peer, "Other user's name")
	check := func(c callNotice, want id.RoomID, contains string) {
		t.Helper()
		room, body := u.routeCall(c)
		if room != want || !strings.Contains(body, contains) || strings.Contains(body, "Other user's name") || (room == "" && body != "") {
			t.Fatalf("%+v => %s %q, want %s %q", c, room, body, want, contains)
		}
	}
	dm := callNotice{caller: peer, video: true}
	check(dm, u.ControlRoomID, "Входящий видеозвонок в MAX\nОт: Личное имя")
	check(callNotice{caller: 8001}, u.ControlRoomID, "Пользователь 8001")
	check(callNotice{chat: -cid, caller: peer}, u.PortalRooms[-cid], "аудиозвонок")
	check(callNotice{chat: -cid - 1, caller: peer}, "", "")
	check(callNotice{chat: cid, caller: peer + 1}, "", "")
	check(callNotice{caller: 1}, "", "")
	check(callNotice{caller: MaxSystemBotUserID}, "", "")
	u.PortalIgnored[cid] = true
	check(dm, "", "")
	u.PortalIgnored[cid] = false
	u.PortalChatTypes[cid] = "BOT"
	check(dm, "", "")
	u.PortalChatTypes[cid] = "DIALOG"
	u.ControlRoomID = ""
	check(dm, "", "")
	u.PortalRooms[cid] = "!direct:example.test"
	check(dm, u.PortalRooms[cid], "Принять звонок можно")
	u.IsAuthed = false
	check(dm, "", "")
}

func TestCallNotificationIsolation(t *testing.T) {
	a, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true})
	recentCalls.Clear()
	t.Cleanup(recentCalls.Clear)
	a.ControlRoomID = "!alice:example.test"
	b := NewUser(&DBUser{MXID: "@bob:example.test", ControlRoomID: "!bob:example.test", MaxViewerID: 2, IsAuthed: true}, nil)
	a.rememberPrivateContact(9001, "A", "")
	b.rememberPrivateContact(9001, "B", "")
	c := callNotice{caller: 9001, key: "call"}
	if room, text := a.routeCall(c); room != a.ControlRoomID || !strings.Contains(text, "От: A") {
		t.Fatal(room, text)
	}
	if room, text := b.routeCall(c); room != b.ControlRoomID || !strings.Contains(text, "От: B") {
		t.Fatal(room, text)
	}
	if room, _ := a.routeCall(c); room != "" {
		t.Fatal("duplicate push")
	}
}

func TestLiveCallDispatch(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true, AutoCreateDMsOnMessage: true})
	recentCalls.Clear()
	t.Cleanup(recentCalls.Clear)
	u.ControlRoomID = "!control:example.test"
	ctx := t.Context()
	push := &maxgo.Packet{Opcode: maxgo.OpcodeNotifIncomingCall, Payload: map[string]any{
		"chatId": int64(8000), "call": map[string]any{"callerId": maxgo.NewMaxID(8001), "callId": maxgo.NewMaxID(77), "callType": "VIDEO"},
	}}
	c, ok := parseIncomingCall(push)
	if !ok || !c.video || c.caller != 8001 || c.chat != 8000 || c.missed {
		t.Fatal(c)
	}
	dispatchOpcode(ctx, u, push)
	dispatchOpcode(ctx, u, push)
	att := map[string]any{"_type": "CALL", "hangupType": "MISSED", "conversationId": "77", "callType": "VIDEO"}
	msg := map[string]any{"id": int64(31), "sender": int64(8001), "attaches": []any{att}}
	pkt := &maxgo.Packet{Opcode: maxgo.OpcodeRecvMessage, Payload: map[string]any{"chatId": int64(8000), "message": msg}}
	handleOpcodeMessage(ctx, u, pkt) // history
	msg["status"] = "EDITED"
	dispatchOpcode(ctx, u, pkt)
	delete(msg, "status")
	if rec.messages != 1 {
		t.Fatalf("after push, replay and edit: %d", rec.messages)
	}
	dispatchOpcode(ctx, u, pkt)
	push.Payload = map[string]any{"callerId": 8001, "callId": 77, "status": "MISSED"}
	dispatchOpcode(ctx, u, push)
	att["conversationId"] = "78"
	att["hangupType"] = "REJECTED"
	dispatchOpcode(ctx, u, pkt)
	u.PortalIgnored[8000] = true
	att["hangupType"] = "MISSED"
	dispatchOpcode(ctx, u, pkt)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.messages != 2 || len(rec.rooms) != 0 || len(u.PortalRooms) != 0 {
		t.Fatalf("messages=%d rooms=%v", rec.messages, rec.rooms)
	}
	for _, name := range rec.registrations {
		if name != "maxbot" {
			t.Fatalf("registered ghost: %s", name)
		}
	}
}

func TestCallStatuses(t *testing.T) {
	for _, status := range []string{"HUNGUP", "REJECTED", "ENDED", "ACCEPTED", "unknown"} {
		if _, ok := parseIncomingCall(&maxgo.Packet{Payload: map[string]any{"callerId": 42, "status": status}}); ok {
			t.Errorf("treated %s as ringing", status)
		}
	}
	if _, ok := parseIncomingCall(&maxgo.Packet{Payload: map[string]any{"chatId": 42, "outgoing": true}}); ok {
		t.Error("outgoing call treated as incoming")
	}
	if _, ok := parseIncomingCall(&maxgo.Packet{Cmd: 1, Payload: map[string]any{"callerId": 42}}); ok {
		t.Error("response treated as a call")
	}
	for status, want := range map[string]string{"HUNGUP": "завершён", "REJECTED": "отклонён", "CANCELED": "отменён", "MISSED": "Пропущенный"} {
		if body := callSummary(map[string]any{"hangupType": status}); !strings.Contains(body, want) {
			t.Error(body)
		}
	}
	if body := callSummary(map[string]any{"hangupType": "HUNGUP", "duration": 73}); !strings.Contains(body, "1 мин 13 сек") {
		t.Error(body)
	}
}

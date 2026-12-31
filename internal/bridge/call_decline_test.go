package bridge

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
)

const dmConversation = "d58a7380-8d75-4521-a63f-5159aef7a4ec"

func TestActionableCallPush(t *testing.T) {
	base := map[string]any{"chatId": int64(0), "conversationId": dmConversation, "callerId": int64(7101), "type": "AUDIO"}
	for _, tc := range []struct {
		field  string
		value  any
		action bool
	}{
		{"type", "AUDIO", true}, {"type", "VIDEO", true}, {"type", "GROUP", false}, {"type", "unknown", false},
		{"time", int64(10000), false}, {"chatId", int64(-30), false}, {"chatId", nil, false}, {"chatId", "bad", false},
		{"callerId", nil, false}, {"outgoing", true, false}, {"status", "ACCEPTED", false},
		{"status", "MISSED", false}, {"conversationId", "123", false}, {"conversationId", nil, false},
	} {
		payload := maps.Clone(base)
		payload[tc.field] = tc.value
		c, ok := parseIncomingCall(&maxgo.Packet{Opcode: 137, Payload: payload})
		if (ok && c.conversation == dmConversation) != tc.action {
			t.Errorf("wrong action for %s=%v", tc.field, tc.value)
		}
	}
}

func setupDeclineTest(t *testing.T) (*User, *event.Event) {
	t.Helper()
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true})
	u.ControlRoomID = "!control:example.test"
	AppConfig.MAX.ExperimentalCallDeclineFor = string(u.MXID)
	AppConfig.Bridge.Encryption.Require = true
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
			if pkt.Opcode == 158 {
				t.Error("unexpected calls API access")
				return
			}
			raw, _ := maxgo.EncodePacket(1, pkt.Seq, pkt.Opcode, map[string]any{"ok": true})
			if conn.WriteMessage(websocket.BinaryMessage, raw) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	u.MaxClient = maxgo.NewClient("ws"+strings.TrimPrefix(srv.URL, "http"), "")
	u.MaxClient.SetAuth("fake", u.MaxViewerID)
	if err := u.MaxClient.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.StopClient)
	evt := &event.Event{Type: event.EventMessage, RoomID: u.ControlRoomID, Sender: u.MXID}
	evt.Mautrix.WasEncrypted = true
	evt.Content.Parsed = &event.MessageEventContent{MsgType: event.MsgText, Body: "!Отклонить", RelatesTo: &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: "$ring"}}}
	return u, evt
}

func TestDeclineOnlyByReply(t *testing.T) {
	u, evt := setupDeclineTest(t)
	call := callNotice{conversation: dmConversation, caller: 7101}
	AppConfig.MAX.ExperimentalCallDeclineFor = ""
	if u.offerCallDecline(call, evt.RoomID) != nil {
		t.Fatal("enabled by default")
	}
	AppConfig.MAX.ExperimentalCallDeclineFor = string(u.MXID)
	p := u.offerCallDecline(call, evt.RoomID)
	if p == nil || u.claimCall(evt) != nil {
		t.Fatal("action must wait for the encrypted event")
	}
	u.bindCall(p, "$ring")
	for _, change := range []func(*event.Event){
		func(e *event.Event) { e.Mautrix.WasEncrypted = false },
		func(e *event.Event) { e.Sender = "@bob:example.test" },
		func(e *event.Event) { e.RoomID = "!other:example.test" },
		func(e *event.Event) { e.Content.AsMessage().NewContent = &event.MessageEventContent{} },
		func(e *event.Event) { e.Content.AsMessage().RelatesTo = nil },
		func(e *event.Event) {
			e.Content.AsMessage().RelatesTo = &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: "$old"}}
		},
	} {
		bad := *evt
		msg := *evt.Content.AsMessage()
		bad.Content.Parsed = &msg
		change(&bad)
		if u.claimCall(&bad) != nil {
			t.Fatal("invalid command accepted")
		}
	}
	u.PortalIgnored[7100] = true
	if u.claimCall(evt) != nil {
		t.Fatal("ignored contact")
	}
	u.PortalIgnored[7100] = false
	u.MaxViewerID++
	if u.claimCall(evt) != nil {
		t.Fatal("changed login")
	}
	u.MaxViewerID--
	var n atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if u.claimCall(evt) != nil {
				n.Add(1)
			}
		})
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatal("duplicate claims", n.Load())
	}
}

func TestDeclineExpires(t *testing.T) {
	u, evt := setupDeclineTest(t)
	call := callNotice{conversation: dmConversation, caller: 7101}
	defer closedCalls.Clear()
	offer := func() *pendingCall {
		p := u.offerCallDecline(call, evt.RoomID)
		if p == nil {
			t.Fatal("missing action")
		}
		u.bindCall(p, "$ring")
		return p
	}
	old := offer()
	current := offer()
	u.finishCall(old)
	if old.ctx.Err() != context.Canceled || current.ctx.Err() != nil {
		t.Fatal("wrong call canceled")
	}
	u.endCallFromData(map[string]any{"conversationId": "unrelated"})
	if current.ctx.Err() != nil {
		t.Fatal("unrelated end event")
	}
	handleOpcodeIncomingCall(t.Context(), u, &maxgo.Packet{Opcode: 137, Payload: map[string]any{"status": "ANSWERED", "conversationId": strings.ToUpper(dmConversation)}})
	if u.claimCall(evt) != nil || current.ctx.Err() == nil {
		t.Fatal("answered call remained actionable")
	}
	if u.offerCallDecline(call, evt.RoomID) != nil {
		t.Fatal("late ring after answer")
	}
	call.conversation = "d58a7380-8d75-4521-a63f-5159aef7a4ed"
	offer()
	dispatchOpcode(t.Context(), u, &maxgo.Packet{Opcode: 165, Payload: map[string]any{"callHistoryItems": []any{map[string]any{"conversationId": call.conversation}}}})
	if u.claimCall(evt) != nil {
		t.Fatal("history entry failed to close call")
	}
	call.conversation = "d58a7380-8d75-4521-a63f-5159aef7a4ee"
	offer().cancel()
	if u.claimCall(evt) != nil {
		t.Fatal("expired call accepted")
	}
	offer()
	u.StopClient()
	if u.claimCall(evt) != nil {
		t.Fatal("logout did not close call")
	}
}

func TestCallDeclineConfig(t *testing.T) {
	cfg := Config{}
	for _, tc := range []struct {
		manual, require bool
		owner           string
		valid           bool
	}{
		{true, true, "@alice:example.org", true},
		{false, true, "@alice:example.org", false},
		{true, false, "@alice:example.org", false},
		{true, true, "*", false},
		{false, false, "", true},
	} {
		cfg.Sync.ManualPortals = tc.manual
		cfg.Bridge.Encryption.Require = tc.require
		cfg.MAX.ExperimentalCallDeclineFor = tc.owner
		err := cfg.Validate()
		denied := err != nil && strings.Contains(err.Error(), "experimental_call_decline_for")
		if denied == tc.valid {
			t.Errorf("unexpected setting validation for %+v", tc)
		}
	}
}

func TestWebCallDMVariants(t *testing.T) {
	u, evt := setupDeclineTest(t)
	vcp := syntheticVCP(t, map[string]any{"tkn": "fake", "wse": "wss://example.invalid"})
	for _, tc := range []struct {
		id    any
		valid bool
	}{
		{nil, true}, {maxgo.NewMaxID(0), true}, {maxgo.NewMaxID(7100), true}, {int64(7100), true},
		{int64(777), false}, {int64(-7100), false}, {"bad", false}, {"7100x", false},
	} {
		data := map[string]any{"conversationId": dmConversation, "callerId": int64(7101), "type": "AUDIO", "vcp": vcp}
		if tc.id != nil {
			data["chatId"] = tc.id
		}
		c, ok := parseIncomingCall(&maxgo.Packet{Opcode: 137, Payload: data})
		p := u.offerCallDecline(c, evt.RoomID)
		if (ok && p != nil) != tc.valid {
			t.Errorf("unexpected offer for %v", tc.id)
		}
		if p != nil {
			u.finishCall(p)
		}
	}
}

func TestOneShotRingProbe(t *testing.T) {
	t.Cleanup(closedCalls.Clear)
	u, evt := setupDeclineTest(t)
	var buf bytes.Buffer
	old := callProbeLog.Writer()
	callProbeLog.SetOutput(&buf)
	t.Cleanup(func() { callProbeLog.SetOutput(old) })
	AppConfig.MAX.ExperimentalCallDeclineFor = ""
	AppConfig.MAX.CallProbeFor = string(u.MXID)
	AppConfig.MAX.CallProbeUntil = time.Now().Add(time.Minute)
	evt.RoomID = "!dm:example.test"
	AppConfig.MAX.RingProbeRoom = string(evt.RoomID)
	c := callNotice{conversation: dmConversation, caller: 7101}
	cid := u.MaxViewerID ^ c.caller
	u.PortalRooms[cid] = evt.RoomID
	u.PortalChatTypes[cid] = "DIALOG"
	if u.callProbeEnabled() || u.offerCallDecline(c, u.ControlRoomID) != nil {
		t.Fatal("scope")
	}
	c.video = true
	if u.offerCallDecline(c, evt.RoomID) != nil {
		t.Fatal("video")
	}
	c.video = false
	p := u.offerCallDecline(c, evt.RoomID)
	if p == nil || p.decline != nil || !p.ringProbe {
		t.Fatal("expected observation only")
	}
	u.bindCall(p, "$ring")
	u.bindCall(p, "$again")
	other := "a" + dmConversation[1:]
	u.endCallFromData(map[string]any{"conversationId": other})
	if p.ctx.Err() != nil || u.claimCall(evt) != nil {
		t.Fatal("unrelated end or claim")
	}
	u.endCallFromData(map[string]any{"conversationId": dmConversation})
	c.conversation = "b" + dmConversation[1:]
	if p.ctx.Err() == nil || u.offerCallDecline(c, evt.RoomID) != nil {
		t.Fatal("did not stop permanently")
	}
	if buf.String() != "[CallProbe] ring=start\n[CallProbe] ring=remote_end\n[CallProbe] ring=stop\n" {
		t.Fatal("unexpected markers")
	}
}

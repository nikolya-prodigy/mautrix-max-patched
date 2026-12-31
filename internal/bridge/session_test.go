package bridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

func TestSessionRejectionClassification(t *testing.T) {
	for _, tc := range []struct {
		code, msg string
		opcode    int16
		reject    bool
	}{
		{"auth.token-invalid", "", maxgo.OpcodeLoginToken, true},
		{"login.token", "", maxgo.OpcodeLoginToken, true},
		{"", "FAIL_LOGIN_TOKEN", maxgo.OpcodeAuth, true},
		{"proto.state", "", maxgo.OpcodeLoginToken, false},
		{"login.token-rate-limit", "", maxgo.OpcodeLoginToken, false},
		{"login.token", "", maxgo.OpcodeVerifySMS, false},
		{"", "FAIL_LOGIN_TOKEN", maxgo.OpcodeRequestSMS, false},
		{"", "auth.token-invalid", maxgo.OpcodeLoginToken, false},
	} {
		p := &maxgo.Packet{Cmd: 3, Opcode: tc.opcode, Payload: map[string]any{"error": tc.code, "message": tc.msg}}
		if sessionRejected(p) != tc.reject {
			t.Errorf("classification %s %d", tc.code, tc.opcode)
		}
		p.Cmd = 1
		if sessionRejected(p) {
			t.Fatal("successful response invalidated login")
		}
	}
}

func TestSessionRecoveryPreservesPortal(t *testing.T) {
	ctx := t.Context()
	db := initTestDB(t)
	const phone = "+70000000000"
	u := NewUser(&DBUser{MXID: "@alice:example.test", Phone: phone, MaxViewerID: 123, DeviceID: "same", Token: "secret"}, db)
	u.PortalRooms[56] = "!room:example.test"
	u.PortalChatTypes[56] = "DIALOG"
	if err := u.SaveToDB(); err != nil {
		t.Fatal(err)
	}
	u.SavePortal(56)
	t.Cleanup(func() { DeleteRoomChatIDMapping("!room:example.test") })
	stale := maxgo.NewClient("", "")
	current := maxgo.NewClient("", "")
	u.MaxClient = current
	u.expireSession(stale)
	if u.Token == "" || u.MaxClient != current {
		t.Fatal("late rejection dropped new session")
	}
	u.noteOffline(current)
	u.expireSession(current)
	u.expireSession(current)
	if u.disconnectTimer != nil || u.MaxClient != nil {
		t.Fatal("retries left active")
	}
	row, err := db.GetUser(u.MXID)
	if err != nil || row.IsAuthed || row.Token != "" || row.MaxViewerID != 123 || row.Phone != phone {
		t.Fatal("incorrect persisted recovery state")
	}
	restored := NewUser(row, db)
	if restored.PortalRooms[56] != "!room:example.test" {
		t.Fatal("portal lost")
	}
	icon, text := restored.sessionStatus()
	if icon != "🔴" || !strings.Contains(text, "Восстановить") || strings.Contains(text, phone) {
		t.Fatal("missing or unsafe recovery guidance")
	}
	restored.ControlRoomID = "!ctrl:example.test"
	if msg := restored.recoverSession(ctx, "@other:example.test", restored.ControlRoomID); !strings.Contains(msg, "только") {
		t.Fatal("other user could recover")
	}
	if msg := restored.recoverSession(ctx, u.MXID, "!room:example.test"); !strings.Contains(msg, "только") {
		t.Fatal("portal could start recovery")
	}
	_, cancel := context.WithCancel(ctx)
	defer cancel()
	sess := startCDPSession(u.MXID, cancel)
	defer finishCDPSession(u.MXID, sess)
	if msg := restored.recoverSession(ctx, u.MXID, restored.ControlRoomID); !strings.Contains(msg, "уже") {
		t.Fatal("duplicate login")
	}
	if msg := restored.installLogin(sess, 234, phone, "wrong"); msg == "" || restored.Token != "" {
		t.Fatal("accepted different account")
	}
	if msg := restored.installLogin(sess, 123, phone, "fresh"); msg != "" {
		t.Fatal(msg)
	}
	if restored.Token != "fresh" || restored.DeviceID != "same" || !restored.IsAuthed || restored.PortalRooms[56] != "!room:example.test" {
		t.Fatal("login not restored")
	}
	if icon, _ := restored.sessionStatus(); icon != "🟡" {
		t.Fatal("claimed connection before ACK")
	}
	restored.Logout(ctx)
	if restored.Token != "" || restored.IsAuthed || restored.MaxClient != nil {
		t.Fatal("logout still active")
	}
	restored.installLogin(sess, 123, phone, "stale")
	if restored.Token != "" {
		t.Fatal("cancelled login was installed")
	}
}

func TestClientRejectsSavedSession(t *testing.T) {
	old := AppConfig
	t.Cleanup(func() { AppConfig = old })
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(done)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			p, err := maxgo.DecodePacket(data)
			if err != nil {
				return
			}
			cmd := uint8(1)
			payload := map[string]any{"ok": true}
			if p.Opcode == maxgo.OpcodeLoginToken {
				cmd = 3
				payload = map[string]any{"error": "auth.token-invalid"}
			}
			msg, err := maxgo.EncodePacket(cmd, p.Seq, p.Opcode, payload)
			if err != nil {
				return
			}
			if conn.WriteMessage(websocket.BinaryMessage, msg) != nil {
				return
			}
		}
	}))
	defer server.Close()
	AppConfig.MAX.WSURL = "ws" + strings.TrimPrefix(server.URL, "http")
	u := NewUser(&DBUser{MXID: "@local:example.test", MaxViewerID: 789, Token: "dummy"}, nil)
	if err := u.StartClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer u.StopClient()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("rejected connection left open")
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.MaxClient != nil || u.Token != "" || u.IsAuthed || u.disconnectTimer != nil {
		t.Fatal("session not terminated cleanly")
	}
}

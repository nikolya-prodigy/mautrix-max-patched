package bridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
)

func TestRequiredEncryptionNoPlaintextFallback(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true})
	AppConfig.Bridge.Encryption = EncryptionConfig{Require: true, Allow: true, Default: true}
	const room = "!group:example.test"
	u.PortalRooms[-1234] = room
	u.PortalChatTypes[-1234] = "GROUP"
	ctx := context.Background()
	handleOpcodeMessage(ctx, u, &maxgo.Packet{Payload: map[string]any{
		"chatId": int64(-1234), "message": map[string]any{"sender": int64(6001), "id": int64(901001), "text": "private"},
	}})
	sendE2EEEvent(ctx, room, event.MessageEventContent{MsgType: event.MsgNotice, Body: "private"})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.messages != 0 || len(rec.registrations) != 0 {
		t.Fatal("missing crypto must block relay and notices without registering authors")
	}
	if initialEncryptionState()[0].Type != event.StateEncryption {
		t.Fatal("missing initial room encryption")
	}
}

func TestBotOnlyGroup(t *testing.T) {
	zero := 0
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, GroupSenderLimit: &zero})
	u.PortalRooms[-1234] = "!group:example.test"
	u.PortalChatTypes[-1234] = "GROUP"
	handleOpcodeMessage(context.Background(), u, &maxgo.Packet{Payload: map[string]any{
		"chatId": int64(-1234), "message": map[string]any{"sender": int64(6001), "id": int64(901001), "text": "test"},
	}})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.messages != 1 {
		t.Fatalf("relayed %d messages", rec.messages)
	}
	for _, name := range rec.registrations {
		if name != "maxbot" {
			t.Fatalf("registered %s", name)
		}
	}
}

func TestRequiredEncryptionMedia(t *testing.T) {
	setupSyncPolicyTest(t, SyncConfig{})
	AppConfig.Bridge.Encryption.Require = true
	uploaded := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/upload") {
			http.Error(w, "unexpected path", 400)
			return
		}
		if r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("wrong media type")
		}
		b, _ := io.ReadAll(r.Body)
		uploaded <- b
		io.WriteString(w, `{"content_uri":"mxc://example.test/test"}`)
	}))
	defer server.Close()
	if err := as.SetHomeserverURL(server.URL); err != nil {
		t.Fatal(err)
	}
	const clear = "private attachment"
	url, file, err := uploadRelayMedia(context.Background(), []byte(clear), "image/png")
	if err != nil || url != "" || file == nil {
		t.Fatalf("missing encrypted media: %v", err)
	}
	data := <-uploaded
	if string(data) == clear {
		t.Fatal("clear upload")
	}
	raw, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	var received event.EncryptedFileInfo
	if err = json.Unmarshal(raw, &received); err != nil {
		t.Fatal(err)
	}
	decoded, err := received.Decrypt(data)
	if err != nil || string(decoded) != clear {
		t.Fatalf("media roundtrip failed: %v", err)
	}
}

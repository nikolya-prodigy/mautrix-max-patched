package bridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

func TestResolveMissingChatTitles(t *testing.T) {
	u, rec := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true, AutoCreateDMsOnMessage: true, TrackGhostUsage: true})
	u.DB = initTestDB(t)
	system := u.MaxViewerID ^ MaxSystemBotUserID
	for cid, kind := range map[int64]string{6000: "DIALOG", 8000: "BOT", system: "BOT", 7000: "DIALOG", 1: "DIALOG", -10: "GROUP", -11: "CHANNEL"} {
		u.PortalTitles[cid], u.PortalChatTypes[cid] = "", kind
	}
	u.PortalTitles[7000] = "Личное имя"
	u.PortalTitles[8000] = "Пользователь 9001"
	u.ChatToUserID.Store(int64(8000), int64(9001))
	for cid := range u.PortalTitles {
		u.SavePortal(cid)
	}
	contactNames.Store(int64(6001), "Other owner's contact")
	other := NewUser(&DBUser{MXID: "@bob:example.test", MaxViewerID: 2, IsAuthed: true}, u.DB)
	other.PortalTitles[6000] = "Other title"
	other.PortalTitles[6001^other.MaxViewerID] = "Другой контакт"
	other.SavePortal(6001 ^ other.MaxViewerID)
	other.SavePortal(6000)

	var requests, forwarded atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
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
			reply := map[string]any{"ok": true}
			if pkt.Opcode == maxgo.OpcodeGetChats {
				requests.Add(1)
				m, _ := pkt.Payload.(map[string]any)
				ids, _ := m["contactIds"].([]any)
				var got []int64
				for _, raw := range ids {
					got = append(got, parseMaxInt64(raw))
				}
				slices.Sort(got)
				if !slices.Equal(got, []int64{6001, 9001}) {
					t.Errorf("unexpected profile requests %v", got)
				}
				reply["contacts"] = []any{
					map[string]any{"id": maxgo.NewMaxID(6001), "names": []any{map[string]any{"type": "ONEME", "name": "Анна"}}},
					map[string]any{"id": maxgo.NewMaxID(9001), "firstName": "Сервис", "options": []any{"BOT"}},
					map[string]any{"id": maxgo.NewMaxID(7001), "firstName": "Unrequested", "options": []any{"BOT"}},
				}
			}
			buf, err := maxgo.EncodePacket(1, pkt.Seq, pkt.Opcode, reply)
			if err != nil {
				t.Error(err)
				return
			}
			if conn.WriteMessage(websocket.BinaryMessage, buf) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	cli := maxgo.NewClient("ws"+strings.TrimPrefix(srv.URL, "http"), "")
	cli.SetAuth("tok", 1)
	cli.OnPacket(func(p *maxgo.Packet) {
		if p.Opcode == maxgo.OpcodeGetChats {
			forwarded.Add(1)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := cli.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	u.MaxClient = cli
	u.resolveMissingChatTitles(ctx)
	u.resolveMissingChatTitles(ctx)
	if requests.Load() != 1 || forwarded.Load() != 0 {
		t.Fatalf("requests=%d shared responses=%d", requests.Load(), forwarded.Load())
	}
	for cid, want := range map[int64]string{6000: "Анна", 7000: "Личное имя", 8000: "Сервис", system: MaxSystemBotTitle, -10: "", -11: ""} {
		p, err := u.DB.GetPortal(cid, u.MXID)
		if err != nil || p == nil || p.Title != want || u.PortalTitles[cid] != want {
			t.Errorf("chat %d: want %q in memory and storage, got %+v, %v", cid, want, p, err)
		}
	}
	if p, err := u.DB.GetPortal(6000, other.MXID); err != nil || p == nil || p.Title != "Other title" {
		t.Fatal("overwrote another owner's title")
	}
	if p, err := u.DB.GetPortal(6001^other.MaxViewerID, other.MXID); err != nil || p == nil || p.Title != "Другой контакт" {
		t.Error("changed another owner’s name for the same MAX contact")
	}
	if _, ok := u.serviceContacts.Load(int64(7001)); ok {
		t.Error("accepted unsolicited profile")
	}
	if _, ok := u.serviceContacts.Load(int64(9001)); !ok {
		t.Error("lost bot marker")
	}
	_, direct, bots := getSortedChatEntries(u)
	if len(direct) != 3 || direct[1].title != "Анна" || len(bots) != 2 {
		t.Errorf("unexpected list: %v %v", direct, bots)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.rooms)+len(rec.registrations)+rec.messages != 0 {
		t.Fatal("profile lookup made Matrix changes")
	}
}

func TestMissingChatTitlesOffline(t *testing.T) {
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, IsolateContacts: true})
	u.PortalTitles[6000], u.PortalChatTypes[6000] = "", "DIALOG"
	contactNames.Store(int64(6001), "Other owner's contact")
	u.resolveMissingChatTitles(t.Context())
	_, direct, _ := getSortedChatEntries(u)
	if len(direct) != 1 || direct[0].title != "Пользователь 6001" {
		t.Fatalf("expected fallback, got %v", direct)
	}
}

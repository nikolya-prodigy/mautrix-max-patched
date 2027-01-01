package maxgo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type callTransport func(*http.Request) (*http.Response, error)

func (f callTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const testConversation = "d58a7380-8d75-4521-a63f-5159aef7a4ec"

func TestDeclineCallProtocol(t *testing.T) {
	srv := newMockMaxWSServer(t, nil)
	var tokens atomic.Int32
	srv.handler = func(conn *websocket.Conn, pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeInit, OpcodeLoginToken:
			_ = srv.sendPacket(conn, 1, pkt.Seq, pkt.Opcode, map[string]any{"ok": true})
		case 158:
			tokens.Add(1)
			fields, ok := pkt.Payload.(map[string]any)
			if pkt.Cmd != 0 || !ok || len(fields) != 0 {
				t.Error("unexpected calls token request")
			}
			_ = srv.sendPacket(conn, 1, pkt.Seq, pkt.Opcode, map[string]any{"token": "test-call-token"})
		}
	}
	c := NewClient(srv.wsURL, "")
	c.SetAuth("main-login-secret", 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.PrepareCallDecline(2, testConversation) != nil || c.PrepareCallDecline(1, "123") != nil {
		t.Fatal("wrong owner or invalid ID accepted")
	}
	for _, tc := range []struct {
		name, login, result string
		requests            int
		wantOK              bool
	}{
		{"ok", `{"session_key":"test-key"}`, "{}", 2, true},
		{"decline failed", `{"session_key":"test-key"}`, `{"error_code":401,"error":"test-key"}`, 2, false},
		{"ambiguous", `{"session_key":"test-key"}`, "null", 2, false},
		{"login failed", `{"error_code":401}`, "", 1, false},
		{"redirect", "redirect", "", 1, false},
		{"too large", strings.Repeat(" ", 65537) + `{"session_key":"test-key"}`, "", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			transport := callTransport(func(req *http.Request) (*http.Response, error) {
				n++
				if req.URL.String() != callsEndpoint || req.Method != "POST" || req.ParseForm() != nil ||
					strings.Contains(req.PostForm.Encode(), "main-login-secret") {
					t.Fatal("wrong destination or leaked login")
				}
				form := req.PostForm
				reply := tc.login
				if n == 1 {
					var data map[string]any
					if form.Get("method") != "auth.anonymLogin" || json.Unmarshal([]byte(form.Get("session_data")), &data) != nil ||
						data["auth_token"] != "test-call-token" || data["client_type"] != "SDK_JS" || len(form) != 4 {
						t.Fatal("bad calls login")
					}
				} else {
					if n != 2 || form.Get("method") != "vchat.hangupConversation" || form.Get("conversationId") != testConversation ||
						form.Get("session_key") != "test-key" || form.Get("reason") != "REJECTED" || len(form) != 6 {
						t.Fatal("invalid or repeated decline")
					}
					reply = tc.result
				}
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply))}
				if reply == "redirect" {
					resp.StatusCode = 307
					resp.Header.Set("Location", "https://invalid.example/")
				}
				return resp, nil
			})
			before := tokens.Load()
			decline := c.prepareCallDecline(1, testConversation, transport)
			if decline == nil || tokens.Load() != before || n != 0 {
				t.Fatal("preparing an action must be passive")
			}
			err := decline(ctx)
			if (err == nil) != tc.wantOK || n != tc.requests || tokens.Load() != before+1 {
				t.Fatalf("unexpected result with %d requests: %v", n, err)
			}
			if err != nil && strings.Contains(err.Error(), "test-key") {
				t.Fatal("leaked session key")
			}
		})
	}
	t.Run("operator audio test", func(t *testing.T) {
		for _, accepted := range []bool{false, true} {
			posts, started := 0, 0
			action := c.prepareCallAction(1, testConversation, callTransport(func(req *http.Request) (*http.Response, error) {
				posts++
				if req.ParseForm() != nil {
					t.Fatal("form")
				}
				body := `{"session_key":"fake","uid":"42","external_user_id":"1"}`
				if posts > 1 {
					if req.Form.Get("method") != "vchat.hangupConversation" || req.Form.Get("reason") != "HUNGUP" || req.Form.Get("conversationId") != testConversation {
						t.Fatal("wrong hangup")
					}
					body = "{}"
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}), func(ctx context.Context, uid string) bool {
				started++
				if uid != "42" {
					t.Fatal("uid")
				}
				return accepted
			})
			if started != 0 || posts != 0 || action == nil {
				t.Fatal("not passive")
			}
			err := action(ctx)
			if started != 1 || (err == nil) != accepted || (accepted && posts != 2) || (!accepted && posts != 1) {
				t.Fatal("incorrect action")
			}
		}
	})
	t.Run("answered during login", func(t *testing.T) {
		active, stop := context.WithCancel(ctx)
		defer stop()
		posts := 0
		decline := c.prepareCallDecline(1, testConversation, callTransport(func(req *http.Request) (*http.Response, error) {
			posts++
			stop()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"session_key":"test-key"}`))}, nil
		}))
		if decline(active) == nil || posts != 1 {
			t.Fatal("sent decline after cancellation")
		}
	})
	old := c.PrepareCallDecline(1, testConversation)
	before := tokens.Load()
	c.Close()
	if old == nil || old(ctx) == nil || tokens.Load() != before {
		t.Fatal("stale socket allowed")
	}
}

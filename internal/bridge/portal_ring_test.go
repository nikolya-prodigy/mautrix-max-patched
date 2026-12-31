package bridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var testRing = portalRing{owner: "@owner:example.org", ghost: "@max_42:example.org", bot: "@bot:example.org", room: "!room:example.org", key: "_@max_42:example.org_MAX_SENDER_1_m.call"}

func ringState(t *testing.T, active bool) []*event.Event {
	t.Helper()
	r := testRing
	var state []*event.Event
	add := func(kind, key string, content any) {
		data, err := json.Marshal(content)
		if err != nil {
			t.Fatal(err)
		}
		e := &event.Event{RoomID: r.room, StateKey: &key, Type: event.Type{Type: kind, Class: event.StateEventType}, ID: "$parent", Sender: r.ghost}
		if err = json.Unmarshal(data, &e.Content); err != nil {
			t.Fatal(err)
		}
		state = append(state, e)
	}
	for _, u := range []id.UserID{r.owner, r.bot, r.ghost} {
		add("m.room.member", string(u), map[string]string{"membership": "join"})
	}
	add("m.room.encryption", "", map[string]string{"algorithm": string(id.AlgorithmMegolmV1)})
	add("m.room.join_rules", "", map[string]string{"join_rule": "invite"})
	add("m.room.power_levels", "", map[string]any{"events": map[string]int{rtcMember.Type: 0}})
	if active {
		add(rtcMember.Type, r.key, r.member("https://example.org/focus"))
	}
	return state
}

func TestRingScope(t *testing.T) {
	r := testRing
	if !r.safeState(ringState(t, false), "") || !r.safeState(ringState(t, true), "$parent") {
		t.Fatal("valid room rejected")
	}
	if r.safeState(ringState(t, true), "") || r.safeState(ringState(t, false), "$parent") {
		t.Fatal("occupied or cleared")
	}
	for _, change := range []func([]*event.Event){
		func(s []*event.Event) { s[0].RoomID = "!other" },
		func(s []*event.Event) { s[0].Content.Raw["membership"] = "leave" },
		func(s []*event.Event) { s[3].Content.Raw["algorithm"] = "other" },
		func(s []*event.Event) { s[4].Content.Raw["join_rule"] = "public" },
		func(s []*event.Event) { s[5].Content.Raw["events"] = map[string]any{} },
		func(s []*event.Event) { s[6].Sender = r.bot },
		func(s []*event.Event) { s[6].ID = "$new" },
		func(s []*event.Event) { s[6].Content.Raw["device_id"] = "another" },
	} {
		s := ringState(t, true)
		change(s)
		if r.safeState(s, "$parent") {
			t.Fatal("unsafe room")
		}
	}
	extra := ringState(t, false)[0]
	*extra.StateKey = "@other:example.org"
	for _, membership := range []string{"invite", "join", "knock"} {
		extra.Content.Raw["membership"] = membership
		if r.safeState(append(ringState(t, true), extra), "$parent") {
			t.Fatal("unexpected member")
		}
	}
}

func TestRingLeaveOwnEventOnly(t *testing.T) {
	var leaves atomic.Int32
	state := ringState(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "GET" {
			json.NewEncoder(w).Encode(state)
			return
		}
		var out map[string]any
		if req.Method != "PUT" || req.URL.Path != "/_matrix/client/v3/rooms/"+string(testRing.room)+"/state/"+rtcMember.Type+"/"+testRing.key || json.NewDecoder(req.Body).Decode(&out) != nil || out == nil || len(out) != 0 {
			t.Error("wrong cleanup")
			http.Error(w, "bad", 400)
			return
		}
		leaves.Add(1)
		w.Write([]byte(`{"event_id":"$left"}`))
	}))
	defer srv.Close()
	cli, err := mautrix.NewClient(srv.URL, testRing.ghost, "")
	if err != nil {
		t.Fatal(err)
	}
	if testRing.leave(cli, "$stale") || !testRing.leave(cli, "$parent") || leaves.Load() != 1 {
		t.Fatal("wrong leave")
	}
}

func TestRingRemoteEndBeforeNotify(t *testing.T) {
	t.Cleanup(closedCalls.Clear)
	u, evt := setupDeclineTest(t)
	AppConfig.MAX.ExperimentalCallDeclineFor = ""
	AppConfig.MAX.CallProbeFor = string(u.MXID)
	AppConfig.MAX.CallProbeUntil = time.Now().Add(8 * time.Second)
	AppConfig.MAX.RingProbeRoom = string(testRing.room)
	AppConfig.MAX.PortalRingService = "https://example.org/focus"
	c := callNotice{conversation: dmConversation, caller: 7101}
	cid := u.MaxViewerID ^ c.caller
	u.PortalRooms[cid] = testRing.room
	u.PortalChatTypes[cid] = "DIALOG"
	p := u.offerCallDecline(c, testRing.room)
	if p == nil {
		t.Fatal("no offer")
	}
	u.bindCall(p, "$notice")
	if p.notice != "" || p.portalService == "" {
		t.Fatal("must not need a bot notice")
	}
	deadline, _ := p.ctx.Deadline()
	if !deadline.Equal(AppConfig.MAX.CallProbeUntil) || !u.currentRing(p) || u.claimCall(evt) != nil {
		t.Fatal("scope")
	}
	u.endCallFromData(map[string]any{"conversationId": dmConversation})
	if u.currentRing(p) || p.ctx.Err() != context.Canceled {
		t.Fatal("still active after end")
	}
}

func TestPortalNotification(t *testing.T) {
	now := time.Now()
	body := testRing.ringContent("$active", now, 12*time.Second)
	if body["slot_id"] != "m.call#ROOM" || body["lifetime"] != int64(12000) || body["sender_ts"] != now.UnixMilli() || body["notification_type"] != "ring" || body["m.call.intent"] != "audio" {
		t.Fatal("wrong notification")
	}
	mentions, err := json.Marshal(body["m.mentions"])
	if err != nil || string(mentions) != `{"user_ids":["@owner:example.org"]}` {
		t.Fatal("must target the owner only")
	}
	rel := body["m.relates_to"].(map[string]any)
	if rel["event_id"] != id.EventID("$active") || rel["rel_type"] != "m.reference" {
		t.Fatal("not bound to membership")
	}
}

func TestObservePortalDecline(t *testing.T) {
	u, _ := setupDeclineTest(t)
	AppConfig.MAX.ExperimentalCallDeclineFor = ""
	AppConfig.MAX.CallProbeFor = string(u.MXID)
	AppConfig.MAX.CallProbeUntil = time.Now().Add(time.Minute)
	AppConfig.MAX.RingProbeRoom = string(testRing.room)
	AppConfig.MAX.PortalRingService = "https://example.org/focus"
	cid := u.MaxViewerID ^ 7101
	u.PortalRooms[cid] = testRing.room
	u.PortalChatTypes[cid] = "DIALOG"
	p := u.offerCallDecline(callNotice{caller: 7101, conversation: dmConversation}, testRing.room)
	if p == nil {
		t.Fatal("no probe")
	}
	defer u.finishCall(p)
	p.rtcEvent = "$ring"
	evt := event.Event{ID: "$decline", Sender: u.MXID, RoomID: testRing.room, Type: event.Type{Type: "org.matrix.msc4310.rtc.decline"}}
	evt.Mautrix.WasEncrypted = true
	evt.Mautrix.TrustState = id.TrustStateVerified
	evt.Mautrix.TrustSource = &id.Device{UserID: u.MXID, DeviceID: "phone"}
	evt.Timestamp = time.Now().UnixMilli()
	p.portalSentAt = evt.Timestamp
	rel := map[string]any{"rel_type": "m.reference", "event_id": "$old"}
	evt.Content.Raw = map[string]any{"m.relates_to": rel}
	if u.observePortalDecline(&evt, cid) {
		t.Fatal("stale")
	}
	rel["event_id"] = "$ring"
	for _, edit := range []func(*event.Event){
		func(e *event.Event) { e.Mautrix.WasEncrypted = false },
		func(e *event.Event) { e.Mautrix.ForwardedKeys = true },
		func(e *event.Event) { e.Mautrix.TrustSource = nil },
		func(e *event.Event) { e.Timestamp -= 12000 },
		func(e *event.Event) {
			e.Mautrix.TrustSource = &id.Device{UserID: "@other:example.org", DeviceID: "phone"}
		},
		func(e *event.Event) { e.Mautrix.TrustState = id.TrustStateDeviceKeyMismatch },
		func(e *event.Event) { e.RoomID = "!other" },
		func(e *event.Event) { e.Sender = "@other:example.org" },
		func(e *event.Event) { e.Type = event.EventMessage },
	} {
		x := evt
		edit(&x)
		if u.observePortalDecline(&x, cid) {
			t.Fatal("wrong event")
		}
	}
	if u.observePortalDecline(&evt, cid+1) || !u.observePortalDecline(&evt, cid) || u.observePortalDecline(&evt, cid) || p.ctx.Err() != nil || p.decline != nil {
		t.Fatal("decline must be observed only once, without side effects")
	}
}

func TestDeclineOnlyOnceWhileRinging(t *testing.T) {
	for _, mode := range []string{"active", "answered", "closed", "changed", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			u, _ := setupDeclineTest(t)
			AppConfig.MAX.ExperimentalCallDeclineFor = ""
			AppConfig.MAX.CallProbeFor = string(u.MXID)
			AppConfig.MAX.CallProbeUntil = time.Now().Add(time.Minute)
			AppConfig.MAX.RingProbeRoom = string(testRing.room)
			AppConfig.MAX.PortalRingService = "https://example.org/focus"
			AppConfig.MAX.PortalRingDecline = true
			cid := u.MaxViewerID ^ 7101
			u.PortalRooms[cid] = testRing.room
			u.PortalChatTypes[cid] = "DIALOG"
			p := u.offerCallDecline(callNotice{caller: 7101, conversation: dmConversation}, testRing.room)
			if p == nil || p.decline == nil || p.declineRequest == nil {
				t.Fatal("missing bound action")
			}
			defer u.finishCall(p)
			calls := 0
			p.decline = func(ctx context.Context) error { calls++; return nil }
			p.rtcEvent = "$ring"
			p.portalSentAt = time.Now().UnixMilli()
			evt := event.Event{ID: "$decline", Sender: u.MXID, RoomID: testRing.room, Timestamp: p.portalSentAt, Type: event.Type{Type: "org.matrix.msc4310.rtc.decline"}}
			evt.Mautrix.WasEncrypted = true
			evt.Mautrix.TrustState = id.TrustStateVerified
			evt.Mautrix.TrustSource = &id.Device{UserID: u.MXID, DeviceID: "phone"}
			evt.Content.Raw = map[string]any{"m.relates_to": map[string]any{"rel_type": "m.reference", "event_id": "$ring"}}
			if !u.observePortalDecline(&evt, cid) || u.observePortalDecline(&evt, cid) {
				t.Fatal("duplicate")
			}
			select {
			case <-p.declineRequest:
			default:
				t.Fatal("missing action")
			}
			switch mode {
			case "answered":
				u.markPortalAnswer(&event.Event{Sender: u.MXID, RoomID: p.room, Type: rtcMember, Content: event.Content{Raw: map[string]any{"device_id": "OTHER"}}})
			case "closed":
				u.finishCall(p)
			case "disabled":
				AppConfig.MAX.PortalRingDecline = false
			}
			for range 2 {
				u.forwardPortalDecline(p, func() bool { return mode != "changed" })
			}
			if (mode == "active" && calls != 1) || (mode != "active" && calls != 0) {
				t.Fatal(calls)
			}
		})
	}
}

type ringTransport func(*http.Request) (*http.Response, error)

func (f ringTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPortalEarlyHangup(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		cancelAfter          time.Duration
		wantJoins, wantRings int
	}{
		{"before publication", 0, 0, 0},
		{"while publishing", 50 * time.Millisecond, 1, 0},
		{"during delay", 2 * time.Second, 1, 0},
		{"immediately before ring", 4100*time.Millisecond - time.Nanosecond, 1, 0},
		{"control", 5 * time.Second, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter == 0 {
					cancel()
				} else {
					timer := time.AfterFunc(tc.cancelAfter, cancel)
					defer timer.Stop()
				}
				cli, err := mautrix.NewClient("https://example.invalid", testRing.ghost, "")
				if err != nil {
					t.Fatal(err)
				}
				state, err := json.Marshal(ringState(t, true))
				if err != nil {
					t.Fatal(err)
				}
				var joins, leaves, rings int
				cli.Client = &http.Client{Transport: ringTransport(func(req *http.Request) (*http.Response, error) {
					var response string
					switch req.Method {
					case http.MethodGet:
						response = string(state)
					case http.MethodPut:
						var c map[string]any
						if err := json.NewDecoder(req.Body).Decode(&c); err != nil {
							return nil, err
						}
						if len(c) == 0 {
							leaves++
							response = `{"event_id":"$left"}`
						} else {
							joins++
							// The server accepted this state update but has not returned the ID yet.
							time.Sleep(100 * time.Millisecond)
							response = `{"event_id":"$parent"}`
						}
					default:
						t.Fatalf("unexpected method %s", req.Method)
					}
					if err := req.Context().Err(); err != nil {
						return nil, err
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
				})}
				start := time.Now()
				stage := testRing.withMembership(ctx, cli, "https://example.invalid", func(parent id.EventID) string {
					rings++
					if parent != "$parent" || time.Since(start) < 4100*time.Millisecond {
						t.Fatal("unbound or premature ring")
					}
					return "done"
				})
				if joins != tc.wantJoins || leaves != joins || rings != tc.wantRings || (stage == "cancelled") != (tc.wantRings == 0) {
					t.Fatalf("join=%d leave=%d ring=%d stage=%s", joins, leaves, rings, stage)
				}
			})
		})
	}
}

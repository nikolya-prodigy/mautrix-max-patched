package cleanup

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestSynapseGuards(t *testing.T) {
	const mxid = "@max_42:example.test"
	const room = "!hidden:example.test"
	list := []Candidate{{UID: 42, Room: room}}
	const me = `{"name":"@max_42:example.test","appservice_id":"max","admin":false,"deactivated":false,"threepids":[],"external_ids":[]}`
	const alone = `{"memberships":{"!hidden:example.test":"join"}}`
	for _, tc := range []struct {
		name, info, rooms string
		allowed           bool
	}{
		{"unused", me, alone, true},
		{"signed sender", me, alone, false},
		{"unknown devices", me, alone, false},
		{"member elsewhere", me, `{"memberships":{"!hidden:example.test":"join","!other:example.test":"join"}}`, false},
		{"invited elsewhere", me, `{"memberships":{"!hidden:example.test":"join","!other:example.test":"invite"}}`, false},
		{"no membership proof", me, `{}`, false},
		{"failed request", me, "", false},
		{"foreign service", `{"name":"@max_42:example.test","appservice_id":"other","admin":false,"deactivated":false,"threepids":[],"external_ids":[]}`, alone, false},
		{"privileged", `{"name":"@max_42:example.test","appservice_id":"max","admin":true,"deactivated":false,"threepids":[],"external_ids":[]}`, alone, false},
		{"incomplete", `{"name":"@max_42:example.test","appservice_id":"max"}`, alone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-only" {
					t.Error("wrong authorization")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /_synapse/admin/v2/users/" + mxid:
					fmt.Fprint(w, tc.info)
				case "GET /_synapse/admin/v2/users/" + mxid + "/devices":
					switch tc.name {
					case "signed sender":
						fmt.Fprint(w, `{"total":1,"devices":[{"device_id":"MAX_SENDER_1"}]}`)
					case "unknown devices":
						fmt.Fprint(w, `{}`)
					default:
						fmt.Fprint(w, `{"total":0,"devices":[]}`)
					}
				case "GET /_synapse/admin/v1/users/" + mxid + "/memberships":
					if tc.rooms == "" {
						http.Error(w, "unavailable", 503)
						return
					}
					fmt.Fprint(w, tc.rooms)
				case "POST /_synapse/admin/v1/deactivate/" + mxid:
					body, _ := io.ReadAll(r.Body)
					if string(body) != `{"erase":false}` {
						t.Error("unexpected deactivation options")
					}
					writes.Add(1)
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			s, err := NewSynapse(srv.URL, "example.test", "max", "test-only")
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			ok, _ := s.Eligible(ctx, list[0])
			if ok != tc.allowed || writes.Load() != 0 {
				t.Fatal("incorrect preview")
			}
			if s.Deactivate(ctx, list, mxid, "!wrong:example.test") == nil || s.Deactivate(ctx, list, "@max_43:example.test", room) == nil {
				t.Fatal("accepted different target")
			}
			err = s.Deactivate(ctx, list, mxid, room)
			if (err == nil) != tc.allowed || (writes.Load() == 1) != tc.allowed || writes.Load() > 1 {
				t.Fatalf("unexpected result %v, POST count %d", err, writes.Load())
			}
		})
	}
}

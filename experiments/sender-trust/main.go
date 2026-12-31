// Local interoperability fixture for the bridge's pinned mautrix-go version.
// No homeserver or existing Matrix credentials are used.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	device id.DeviceID = "TEST"
)

type object = map[string]any
type receiver struct {
	User   id.UserID
	Room   id.RoomID
	Device json.RawMessage
	OTK    json.RawMessage
}
type fixture struct {
	Owner     id.UserID
	Signed    bool
	Receivers []receiver
}
type delivery struct {
	ToDevice any
	Message  *event.EncryptedEventContent
}
type exchange struct {
	Device              object
	Master, SelfSigning any
	Deliveries          map[id.UserID]*delivery
}
type localTransport struct {
	fixture
	exchange
	current id.UserID
}

// Only the public key directory, signature upload, claim and to-device
// endpoints needed for these exchanges are emulated.
func (s *localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var body object
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	path := req.URL.Path
	reply := object{}
	switch {
	case strings.HasSuffix(path, "/keys/upload"):
		if d, ok := body["device_keys"].(object); ok {
			s.Device = d
		}
		reply["one_time_key_counts"] = object{"signed_curve25519": 50}
	case strings.HasSuffix(path, "/keys/device_signing/upload"):
		s.Master = body["master_key"]
		s.SelfSigning = body["self_signing_key"]
	case strings.HasSuffix(path, "/keys/signatures/upload"):
		// A homeserver merges signatures into the existing device record.
		uid := string(s.Owner)
		signed := body[uid].(object)[string(device)].(object)
		for k, v := range signed["signatures"].(object)[uid].(object) {
			s.Device["signatures"].(object)[uid].(object)[k] = v
		}
		reply["failures"] = object{}
	case strings.HasSuffix(path, "/keys/query"):
		devices := map[id.UserID]object{s.Owner: {string(device): s.Device}}
		for _, r := range s.Receivers {
			devices[r.User] = object{string(device): r.Device}
		}
		reply["device_keys"] = devices
	case strings.HasSuffix(path, "/keys/claim"):
		for _, r := range s.Receivers {
			if r.User == s.current {
				reply["one_time_keys"] = map[id.UserID]object{r.User: {string(device): r.OTK}}
			}
		}
	case strings.Contains(path, "/sendToDevice/m.room.encrypted/"):
		messages := body["messages"].(object)
		dest, ok := messages[string(s.current)].(object)
		if !ok || len(messages) != 1 || len(dest) != 1 || dest[string(device)] == nil {
			return nil, fmt.Errorf("unexpected room key recipient")
		}
		s.Deliveries[s.current].ToDevice = dest[string(device)]
	default:
		return nil, fmt.Errorf("unexpected Matrix endpoint %s", path)
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), Request: req}, nil
}

type roomState struct{}

func (roomState) IsEncrypted(context.Context, id.RoomID) (bool, error) { return true, nil }
func (roomState) GetEncryptionEvent(context.Context, id.RoomID) (*event.EncryptionEventContent, error) {
	return &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}, nil
}
func (roomState) FindSharedRooms(context.Context, id.UserID) ([]id.RoomID, error) {
	return nil, nil
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var server localTransport
	check(json.NewDecoder(os.Stdin).Decode(&server.fixture))
	if !regexp.MustCompile(`^@(bot|ghost|author[0-9]+):example\.org$`).MatchString(string(server.Owner)) {
		panic("expected a test user")
	}
	cli, err := mautrix.NewClient("https://example.invalid", server.Owner, "fixture")
	check(err)
	cli.DeviceID = device
	cli.Client = &http.Client{Transport: &server}
	store := crypto.NewMemoryStore(nil)
	machine := crypto.NewOlmMachine(cli, nil, store, roomState{})
	check(machine.Load(ctx))
	check(machine.ShareKeys(ctx, 0))
	if server.Signed {
		keys, err := machine.GenerateCrossSigningKeys()
		check(err)
		check(machine.PublishCrossSigningKeys(ctx, keys, nil))
		own, err := store.GetDevice(ctx, server.Owner, device)
		check(err)
		check(machine.SignOwnDevice(ctx, own))
	}
	server.Deliveries = make(map[id.UserID]*delivery)
	for _, r := range server.Receivers {
		server.current = r.User
		d := &delivery{}
		server.Deliveries[r.User] = d
		_, err = machine.FetchKeys(ctx, []id.UserID{r.User}, true)
		check(err)
		check(machine.ShareGroupSession(ctx, r.Room, []id.UserID{r.User}))
		d.Message, err = machine.EncryptMegolmEvent(ctx, r.Room, event.EventMessage, event.MessageEventContent{MsgType: event.MsgText, Body: "test"})
		check(err)
		if d.ToDevice == nil {
			panic("missing encrypted room key")
		}
	}
	check(json.NewEncoder(os.Stdout).Encode(server.exchange))
}

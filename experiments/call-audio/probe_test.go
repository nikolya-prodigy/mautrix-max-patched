package callaudio

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestProbeGuards(t *testing.T) {
	in := ProbeInput{Conversation: "call", Caller: "22", Viewer: "11", UID: "33", Endpoint: "wss://videowebrtc.okcdn.ru/ws2", Token: "fake"}
	var h hello
	check(t, json.Unmarshal([]byte(`{"conversation":{"id":"call","topology":"DIRECT","participants":[{"id":12,"externalId":{"id":"22"}},{"id":13,"externalId":{"id":"11"}}]}}`), &h))
	if id, ok := h.peer(in); !ok || id != 12 {
		t.Fatal("wrong mapping")
	}
	if _, err := in.signalURL(); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"ws://videowebrtc.okcdn.ru/ws2", "wss://videowebrtc.okcdn.ru.invalid/ws2", "wss://127.0.0.1/ws2", "wss://user@videowebrtc.okcdn.ru/ws2", "wss://videowebrtc.okcdn.ru/ws2?token=x"} {
		in.Endpoint = url
		if _, err := in.signalURL(); err == nil {
			t.Fatal("unsafe endpoint")
		}
	}
	in.Caller = "44"
	if _, ok := h.peer(in); ok {
		t.Fatal("wrong caller accepted")
	}
	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.2", "::1", "224.0.0.1", "192.168.10.1", "100.64.0.1", "host.invalid"} {
		if publicIPv4(net.ParseIP(ip)) {
			t.Fatal("unsafe candidate")
		}
		if _, ok := turnConfig([]string{"turn:" + ip + ":3478"}, "u", "p"); ok {
			t.Fatal("unsafe relay")
		}
	}
	var msg probeEvent
	msg.Peer.ID = -700
	b := peerBinding{participant: 12}
	if b.match(msg) {
		t.Fatal("peer not bound")
	}
	msg.ParticipantID = 12
	msg.ParticipantType = "USER"
	if !b.match(msg) {
		t.Fatal("binding failed")
	}
	msg.ParticipantID = 0
	if !b.match(msg) {
		t.Fatal("known peer rejected")
	}
	msg.Peer.ID++
	if b.match(msg) {
		t.Fatal("peer changed")
	}
}

// A real WebRTC offer, answer, media and ICE over a synthetic local MAX
// signaling socket. The offer is intentionally sent before registered-peer.
func TestIncomingProbe(t *testing.T) {
	t.Run("tones", func(t *testing.T) { checkIncoming(t, false) })
	t.Run("live", func(t *testing.T) { checkIncoming(t, true) })
}
func checkIncoming(t *testing.T, voice bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	frames, err := probeTone(ctx)
	check(t, err)
	caller := newEndpoint(t, 111)
	var heard atomic.Int32
	caller.pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := tr.ReadRTP(); err != nil {
				return
			}
			heard.Add(1)
		}
	})
	offer, err := caller.pc.CreateOffer(nil)
	check(t, err)
	gathered := webrtc.GatheringCompletePromise(caller.pc)
	check(t, caller.pc.SetLocalDescription(offer))
	select {
	case <-gathered:
	case <-ctx.Done():
		t.Fatal("gather")
	}
	conn := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conn <- ws
	}))
	defer server.Close()
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	check(t, err)
	defer ws.Close()
	other := <-conn
	defer other.Close()
	deadline, _ := ctx.Deadline()
	other.SetReadDeadline(deadline)
	ws.SetReadDeadline(deadline)
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	result := make(chan ProbeResult, 1)
	var live, controller *livePipe
	if voice {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		live = &livePipe{Conn: a}
		controller = &livePipe{Conn: b}
	}
	go func() { result <- runPeer(ctx, ws, 12, webrtc.Configuration{}, se, frames, live) }()
	if voice {
		if !controller.handshake(false) {
			t.Fatal("handshake")
		}
		go io.Copy(io.Discard, controller)
	}
	var start signalMessage
	check(t, other.ReadJSON(&start))
	if start.Command != "accept-call" {
		t.Fatal("expected accept")
	}
	check(t, other.WriteJSON(map[string]any{"type": "response", "response": "accept-call", "sequence": 1}))
	check(t, other.WriteJSON(map[string]any{"type": "notification", "notification": "transmitted-data", "peerId": map[string]int{"id": -3}, "data": signalData{SDP: caller.pc.LocalDescription()}}))
	check(t, other.WriteJSON(map[string]any{"type": "notification", "notification": "registered-peer", "participantId": 12, "participantType": "USER", "peerId": map[string]int{"id": -3}}))
	for {
		var reply signalMessage
		check(t, other.ReadJSON(&reply))
		if reply.Command != "transmit-data" || reply.ParticipantID != 12 {
			t.Fatal("wrong target")
		}
		if reply.Data.SDP != nil {
			check(t, caller.pc.SetRemoteDescription(*reply.Data.SDP))
		} else {
			check(t, caller.pc.AddICECandidate(*reply.Data.Candidate))
			break
		}
	}
	select {
	case <-caller.ready:
	case <-ctx.Done():
		t.Fatal("no connection")
	}
	for i := 0; i < 20; i++ {
		check(t, caller.out.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: uint16(i + 1), Timestamp: uint32(i * 960)}, Payload: frames[i]}))
		if voice {
			controller.active.Store(true)
			check(t, controller.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: uint16(i + 1), Timestamp: uint32(i * 960)}, Payload: frames[49-i]}))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if voice {
		controller.Close()
	} else {
		cancel()
	}
	res := <-result
	if voice && (res.Stop != "link_eof" || res.MediaMS < 200) {
		t.Fatalf("missing live reason: %+v", res)
	}
	if !res.Accepted || !res.Connected || !res.Offer || res.Sent < 5 || res.Received < 5 || heard.Load() < 5 {
		t.Fatalf("probe %+v received=%d", res, heard.Load())
	}
}

func TestLiveEmptyRTP(t *testing.T) {
	l := &livePipe{}
	l.active.Store(true)
	if err := l.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Padding: true}}); err != nil || l.received.Load() != 0 || l.stopped() != "" {
		t.Fatal("padding ended call")
	}
}
func TestLiveRequiresController(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	live := &livePipe{Conn: a}
	go func() {
		var v [1]byte
		if _, err := io.ReadFull(b, v[:]); err == nil {
			b.Write([]byte{'N'})
		}
	}()
	if live.handshake(true) {
		t.Fatal("unexpected permission")
	}
}

// Exercise both heartbeat readers while there is no speech. An idle link must
// survive several read deadlines and end when the other process disappears.
func TestSilentLiveRelay(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 11*time.Second)
	defer cancel()
	first := &livePipe{Conn: a}
	second := &livePipe{Conn: b}
	first.relay(ctx, cancel, nil)
	second.relay(ctx, cancel, nil)
	select {
	case <-ctx.Done():
		t.Fatalf("early stop %s %s", first.stopped(), second.stopped())
	case <-time.After(8 * time.Second):
	}
	b.Close()
	select {
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			t.Fatal("EOF didn't stop relay")
		}
	case <-time.After(time.Second):
		t.Fatal("delayed stop")
	}
}

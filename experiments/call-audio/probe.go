package callaudio

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
)

// Input is piped once on stdin. Never include these values in command line
// arguments, logs, metrics, errors, or a persisted configuration.
type ProbeInput struct {
	Conversation, UID, Viewer, Caller             string
	Endpoint, Token, Turn, TurnUser, TurnPassword string
}

// Only fixed status values and counters cross back into the bridge.
type ProbeResult struct {
	Stop                                string
	MediaMS                             int64
	Stage                               string
	Accepted, Offer, Connected          bool
	Sent, Received, RemoteICE, LocalICE int
}

func (in ProbeInput) signalURL() (string, error) {
	u, err := url.Parse(in.Endpoint)
	if err != nil || u.Scheme != "wss" || u.Host != "videowebrtc.okcdn.ru" || u.Path != "/ws2" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || in.Token == "" || in.UID == "" || in.Viewer == "" || in.Caller == "" || in.Caller == in.Viewer || in.Conversation == "" {
		return "", errSignal
	}
	q := url.Values{"userId": {in.UID}, "entityType": {"USER"}, "conversationId": {in.Conversation}, "token": {in.Token},
		"platform": {"WEB"}, "appVersion": {"1.1"}, "version": {"5"}, "device": {"browser"}, "capabilities": {"603F"}, "clientType": {"ONE_ME"}, "tgt": {"start"}}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func publicIPv4(ip net.IP) bool {
	v, ok := netip.AddrFromSlice(ip.To4())
	if !ok || !v.IsGlobalUnicast() || v.IsPrivate() || v.IsLoopback() || v.IsLinkLocalUnicast() {
		return false
	}
	a := v.As4()
	return a[0] != 0 && a[0] < 224 && !(a[0] == 100 && a[1] >= 64 && a[1] < 128) &&
		!(a[0] == 192 && a[1] == 0) && !(a[0] == 198 && (a[1] == 18 || a[1] == 19 || a[1] == 51)) &&
		!(a[0] == 203 && a[1] == 0 && a[2] == 113)
}

// Use relay candidates only; never publish interface addresses. Only
// numeric public IPv4 endpoints on known TURN ports are supported.
func turnConfig(urls []string, user, password string) (webrtc.Configuration, bool) {
	var safe []string
	for _, raw := range urls {
		if len(safe) >= 3 {
			break
		}
		addr, ok := strings.CutPrefix(strings.TrimSpace(raw), "turn:")
		if !ok {
			continue
		}
		addr = strings.TrimSuffix(addr, "?transport=udp")
		host, port, err := net.SplitHostPort(addr)
		if err != nil || (port != "19302" && port != "3478") || !publicIPv4(net.ParseIP(host)) {
			continue
		}
		safe = append(safe, "turn:"+addr)
	}
	if len(safe) == 0 || user == "" || password == "" {
		return webrtc.Configuration{}, false
	}
	return webrtc.Configuration{ICETransportPolicy: webrtc.ICETransportPolicyRelay, ICEServers: []webrtc.ICEServer{{URLs: safe, Username: user, Credential: password}}}, true
}

type hello struct {
	Conversation struct {
		ID           string `json:"id"`
		Topology     string
		Participants []struct {
			ID         int64
			ExternalID struct{ ID, Type string }
		}
	}
	Params struct {
		Turn struct {
			URLs                 []string
			Username, Credential string
		}
	} `json:"conversationParams"`
}

func (h *hello) peer(in ProbeInput) (int64, bool) {
	c := h.Conversation
	if !strings.EqualFold(c.ID, in.Conversation) || (c.Topology != "" && c.Topology != "DIRECT") || len(c.Participants) != 2 {
		return 0, false
	}
	var own, other int64
	for _, p := range c.Participants {
		if p.ID <= 0 || (p.ExternalID.Type != "" && p.ExternalID.Type != "ONE_ME") {
			return 0, false
		}
		switch p.ExternalID.ID {
		case in.Caller:
			other = p.ID
		case in.Viewer:
			own = p.ID
		default:
			return 0, false
		}
	}
	return other, other > 0 && own > 0 && own != other
}

func probeTone(ctx context.Context) ([][]byte, error) {
	// Keep the input synthetic. There is no capture-device path.
	b, err := exec.CommandContext(ctx, "/usr/bin/ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i",
		"sine=frequency=620:sample_rate=48000:duration=1", "-af", "volume=0.45,afade=t=in:d=0.02,afade=t=out:st=0.26:d=0.04", "-ac", "1", "-c:a", "libopus", "-frame_duration", "20", "-page_duration", "20000", "-f", "ogg", "pipe:1").Output()
	if err != nil {
		return nil, errSignal
	}
	r, _, err := oggreader.NewWith(bytes.NewReader(b))
	if err != nil {
		return nil, errSignal
	}
	var frames [][]byte
	for len(frames) < 50 {
		f, _, err := r.ParseNextPage()
		if err != nil {
			return nil, errSignal
		}
		if !bytes.HasPrefix(f, []byte("OpusTags")) {
			frames = append(frames, f)
		}
	}
	return frames, nil
}

type probeEvent struct {
	Type, Notification, Response, ParticipantType string
	ParticipantID                                 int64
	Peer                                          struct{ ID int64 } `json:"peerId"`
	Data                                          signalData
}

// A peer ID is not a participant ID. Some offers omit participantId and
// arrive before registered-peer. Wait for an explicit mapping in that case.
type peerBinding struct{ participant, peer int64 }

func (b *peerBinding) match(e probeEvent) bool {
	if e.ParticipantID != 0 && e.ParticipantID != b.participant || e.ParticipantType != "" && e.ParticipantType != "USER" {
		return false
	}
	if e.Peer.ID != 0 && b.peer != 0 && e.Peer.ID != b.peer {
		return false
	}
	if e.ParticipantID == b.participant && e.ParticipantType == "USER" {
		if e.Peer.ID != 0 {
			b.peer = e.Peer.ID
		}
		return true
	}
	return b.peer != 0 && e.Peer.ID == b.peer
}

func RunProbe(parent context.Context, in ProbeInput) (result ProbeResult) {
	return runProbe(parent, in, nil)
}

func RunLive(parent context.Context, in ProbeInput, c net.Conn) ProbeResult {
	if c == nil {
		return ProbeResult{Stage: "setup"}
	}
	return runProbe(parent, in, &livePipe{Conn: c})
}
func runProbe(parent context.Context, in ProbeInput, live *livePipe) (result ProbeResult) {
	limit := 14 * time.Second
	if live != nil {
		limit = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	result.Stage = "endpoint"
	endpoint, err := in.signalURL()
	if err != nil {
		return
	}
	var frames [][]byte
	if live == nil {
		result.Stage = "tone"
		frames, err = probeTone(ctx)
		if err != nil {
			return
		}
	}
	result.Stage = "dial"
	dial := websocket.Dialer{HandshakeTimeout: 4 * time.Second}
	ws, resp, err := dial.DialContext(ctx, endpoint, http.Header{"Origin": {"https://web.max.ru"}})
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	defer ws.Close()
	stop := context.AfterFunc(ctx, func() { ws.Close() })
	defer stop()
	ws.SetReadLimit(128 << 10)
	deadline, _ := ctx.Deadline()
	ws.SetReadDeadline(deadline)
	ws.SetWriteDeadline(deadline)
	result.Stage = "hello"
	var h hello
	if ws.ReadJSON(&h) != nil {
		return
	}
	result.Stage = "identity"
	peer, ok := h.peer(in)
	if !ok {
		return
	}
	result.Stage = "turn"
	turn := h.Params.Turn
	cfg, ok := turnConfig(turn.URLs, turn.Username, turn.Credential)
	if !ok {
		cfg, ok = turnConfig(strings.Split(in.Turn, ","), in.TurnUser, in.TurnPassword)
	}
	if !ok {
		return
	}
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetRemoteIPFilter(publicIPv4)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	return runPeer(ctx, ws, peer, cfg, se, frames, live)
}

func runPeer(ctx context.Context, ws *websocket.Conn, peer int64, cfg webrtc.Configuration, se webrtc.SettingEngine, frames [][]byte, live *livePipe) (r ProbeResult) {
	r.Stage = "setup"
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
	var engine webrtc.MediaEngine
	if engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 111}, webrtc.RTPCodecTypeAudio) != nil {
		return
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&engine), webrtc.WithSettingEngine(se)).NewPeerConnection(cfg)
	if err != nil {
		return
	}
	defer pc.Close()
	var connectedAt time.Time
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var track *webrtc.TrackLocalStaticSample
	var audio *webrtc.TrackLocalStaticRTP
	var outbound webrtc.TrackLocal
	if live != nil {
		audio, err = webrtc.NewTrackLocalStaticRTP(codec, "probe", "voice")
		outbound = audio
	} else {
		track, err = webrtc.NewTrackLocalStaticSample(codec, "probe", "tone")
		outbound = track
	}
	if err != nil {
		return
	}
	sender, err := pc.AddTrack(outbound)
	if err != nil {
		return
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	if live != nil {
		defer func() {
			if !connectedAt.IsZero() {
				r.MediaMS = time.Since(connectedAt).Milliseconds()
			}
			if ctx.Err() == context.DeadlineExceeded {
				live.mark("timer")
			}
			r.Stop = live.stopped()
		}()
		live.bind(pc, cancel)
		defer func() { r.Received = int(live.received.Load()); r.Sent = int(live.sent.Load()) }()
	} else {
		var received atomic.Int32
		pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			if t.Kind() != webrtc.RTPCodecTypeAudio || !strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypeOpus) {
				return
			}
			for {
				if _, _, err := t.ReadRTP(); err != nil {
					return
				}
				received.Add(1)
			}
		})
		defer func() { r.Received = int(received.Load()) }()
	}
	local := make(chan webrtc.ICECandidateInit, 32)
	connected := make(chan struct{}, 1)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil && (cfg.ICETransportPolicy != webrtc.ICETransportPolicyRelay || c.Typ == webrtc.ICECandidateTypeRelay) {
			v := c.ToJSON()
			if cfg.ICETransportPolicy == webrtc.ICETransportPolicyRelay {
				if i := strings.Index(v.Candidate, " raddr "); i >= 0 {
					v.Candidate = v.Candidate[:i] + " raddr 0.0.0.0 rport 0"
				}
			}
			select {
			case local <- v:
			default:
			}
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if live != nil && (s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateDisconnected) {
			live.mark("ice_lost")
			cancel()
		}
		if s == webrtc.PeerConnectionStateConnected {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	if live != nil {
		if ctx.Err() != nil || !live.handshake(true) {
			live.mark("handshake")
			return
		}
		live.relay(ctx, cancel, audio)
	}
	r.Stage = "accept"
	if ctx.Err() != nil || ws.WriteJSON(map[string]any{"command": "accept-call", "sequence": 1, "mediaSettings": map[string]bool{"isAudioEnabled": true, "isVideoEnabled": false, "isScreenSharingEnabled": false, "isFastScreenSharingEnabled": false, "isAudioSharingEnabled": false, "isAnimojiEnabled": false}}) != nil {
		return
	}
	seq := 1
	send := func(data signalData) error {
		seq++
		b, err := answerSignal(data, peer, seq)
		if err != nil {
			return err
		}
		return ws.WriteMessage(websocket.TextMessage, b)
	}

	incoming := make(chan []byte, 8)
	go func() {
		defer close(incoming)
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			select {
			case incoming <- raw:
			case <-ctx.Done():
				return
			}
		}
	}()
	binding := peerBinding{participant: peer}
	var deferred []probeEvent
	var candidates []webrtc.ICECandidateInit
	var ticker *time.Ticker
	var ticks <-chan time.Time
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	r.Stage = "waiting"
	for {
		select {
		case <-ctx.Done():
			return
		case <-connected:
			if live != nil {
				if connectedAt.IsZero() {
					connectedAt = time.Now()
				}
				live.active.Store(true)
				r.Connected = true
				r.Stage = "audio"
				continue
			}
			if ticker == nil {
				ticker = time.NewTicker(20 * time.Millisecond)
				ticks = ticker.C
				r.Connected = true
				r.Stage = "audio"
			}
		case <-ticks:
			if ctx.Err() != nil || track.WriteSample(media.Sample{Data: frames[r.Sent%len(frames)], Duration: 20 * time.Millisecond}) != nil {
				return
			}
			r.Sent++
			if r.Sent >= 250 {
				r.Stage = "complete"
				return
			}
		case c := <-local:
			if send(signalData{Candidate: &c}) != nil {
				return
			}
			r.LocalICE++
		case raw, ok := <-incoming:
			if !ok {
				if live != nil {
					live.mark("ws_closed")
				}
				return
			}
			var e probeEvent
			if json.Unmarshal(raw, &e) != nil {
				continue
			}
			if e.Type == "response" && e.Response == "accept-call" {
				r.Accepted = true
				continue
			}
			if e.Type != "notification" {
				continue
			}
			switch e.Notification {
			case "hungup", "closed-conversation", "conversation-closed":
				if live != nil {
					live.mark("max_hangup")
				}
				return
			case "participant-added", "participant-joined":
				if live != nil {
					live.mark("roster_changed")
				}
				return
			case "registered-peer", "transmitted-data":
			default:
				continue
			}
			if e.ParticipantID != 0 && e.ParticipantID != peer {
				r.Stage = "unexpected_peer"
				return
			}
			if !binding.match(e) {
				if binding.peer == 0 && e.Peer.ID != 0 && e.ParticipantID == 0 && len(deferred) < 32 {
					deferred = append(deferred, e)
					r.Stage = "binding"
					continue
				}
				r.Stage = "unbound"
				return
			}
			batch := append(deferred, e)
			deferred = nil
			for _, item := range batch {
				if !binding.match(item) {
					r.Stage = "unbound"
					return
				}
				if item.Notification != "transmitted-data" {
					continue
				}
				data := item.Data
				if data.SDP == nil && data.Candidate == nil {
					continue
				}
				if !data.valid(webrtc.SDPTypeOffer) {
					r.Stage = "invalid"
					return
				}
				if data.Candidate != nil {
					r.RemoteICE++
					if pc.RemoteDescription() == nil {
						if len(candidates) >= 64 {
							return
						}
						candidates = append(candidates, *data.Candidate)
					} else {
						_ = pc.AddICECandidate(*data.Candidate)
					}
					continue
				}
				if r.Offer {
					return
				}
				r.Offer = true
				r.Stage = "offer"
				if pc.SetRemoteDescription(*data.SDP) != nil {
					return
				}
				for _, c := range candidates {
					_ = pc.AddICECandidate(c)
				}
				candidates = nil
				answer, err := pc.CreateAnswer(nil)
				if err != nil || !strings.Contains(strings.ToLower(answer.SDP), "opus/48000") {
					return
				}
				r.Stage = "answer"
				if pc.SetLocalDescription(answer) != nil || send(signalData{SDP: &answer}) != nil {
					return
				}
				r.Stage = "ice"
			}
		}
	}
}

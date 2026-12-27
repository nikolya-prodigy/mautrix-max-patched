package callaudio

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os/exec"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
)

type endpoint struct {
	pc    *webrtc.PeerConnection
	out   *webrtc.TrackLocalStaticRTP
	ready chan struct{}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newEndpoint(t *testing.T, pt uint8) *endpoint {
	t.Helper()
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
	var media webrtc.MediaEngine
	check(t, media.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: webrtc.PayloadType(pt)}, webrtc.RTPCodecTypeAudio))
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(&media))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	check(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	track, err := webrtc.NewTrackLocalStaticRTP(codec, "mic", "test")
	check(t, err)
	sender, err := pc.AddTrack(track)
	check(t, err)
	go func() {
		for {
			if _, _, err := sender.ReadRTCP(); err != nil {
				return
			}
		}
	}()
	e := &endpoint{pc: pc, out: track, ready: make(chan struct{}, 1)}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			select {
			case e.ready <- struct{}{}:
			default:
			}
		}
	})
	return e
}

// Exchange SDP in memory. Gather host candidates only on loopback.
func connect(t *testing.T, ctx context.Context, a, b *endpoint) {
	t.Helper()
	pass := func(from, to *endpoint, sdp webrtc.SessionDescription) {
		done := webrtc.GatheringCompletePromise(from.pc)
		check(t, from.pc.SetLocalDescription(sdp))
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("ICE gathering timed out")
		}
		check(t, to.pc.SetRemoteDescription(*from.pc.LocalDescription()))
	}
	offer, err := a.pc.CreateOffer(nil)
	check(t, err)
	pass(a, b, offer)
	answer, err := b.pc.CreateAnswer(nil)
	check(t, err)
	pass(b, a, answer)
	for _, e := range []*endpoint{a, b} {
		select {
		case <-e.ready:
		case <-ctx.Done():
			t.Fatal("WebRTC connection timed out")
		}
	}
}

const frameCount = 50

func tone(t *testing.T, ctx context.Context, hz int) [][]byte {
	t.Helper()
	// One complete 20 ms Opus packet per Ogg page.
	raw, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i",
		fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=1", hz),
		"-ac", "1", "-c:a", "libopus", "-frame_duration", "20", "-page_duration", "20000", "-f", "ogg", "pipe:1").Output()
	check(t, err)
	r, _, err := oggreader.NewWith(bytes.NewReader(raw))
	check(t, err)
	var frames [][]byte
	for len(frames) < frameCount {
		b, _, err := r.ParseNextPage()
		check(t, err)
		if !bytes.HasPrefix(b, []byte("OpusTags")) {
			frames = append(frames, b)
		}
	}
	return frames
}

func TestTwoWayOpus(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(cancel)
	a, b := tone(t, ctx, 440), tone(t, ctx, 730)
	if bytes.Equal(bytes.Join(a, nil), bytes.Join(b, nil)) {
		t.Fatal("expected distinct audio sources")
	}
	// Four peers and two separate DTLS-SRTP sessions. Force payload remapping.
	left, in := newEndpoint(t, 111), newEndpoint(t, 111)
	out, right := newEndpoint(t, 109), newEndpoint(t, 109)
	errs := make(chan error, 2)
	in.pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { errs <- relayOpus(track, out.out) })
	out.pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { errs <- relayOpus(track, in.out) })
	received := func(e *endpoint) <-chan *rtp.Packet {
		ch := make(chan *rtp.Packet, frameCount)
		e.pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for range frameCount {
				packet, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				ch <- packet
			}
		})
		return ch
	}
	lrx, rrx := received(left), received(right)
	connect(t, ctx, left, in)
	connect(t, ctx, right, out)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for i := range frameCount {
		<-tick.C
		h := rtp.Header{Version: 2, Marker: i == 0, SequenceNumber: uint16(100 + i), Timestamp: uint32(i*960 + 960)}
		check(t, left.out.WriteRTP(&rtp.Packet{Header: h, Payload: a[i]}))
		check(t, right.out.WriteRTP(&rtp.Packet{Header: h, Payload: b[i]}))
	}
	verify := func(rx <-chan *rtp.Packet, pt uint8, frames [][]byte) {
		for i, want := range frames {
			select {
			case err := <-errs:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatalf("missing packet %d on PT %d", i, pt)
			case p := <-rx:
				if p.PayloadType != pt || p.SequenceNumber != uint16(100+i) || p.Timestamp != uint32(960+i*960) || !bytes.Equal(p.Payload, want) {
					t.Fatalf("mismatched frame %d on PT %d", i, pt)
				}
			}
		}
	}
	verify(lrx, 111, b)
	verify(rrx, 109, a)
	t.Log("50 Opus frames in each direction, identical payloads across two WebRTC connections")
}

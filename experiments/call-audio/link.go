//go:build cgo && libopus

package callaudio

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Two independent WebRTC sessions. The browser handles MatrixRTC keys.
// Browser ICE always stays on loopback, including in the SSH experiment.
type linkLeg struct {
	pc        *webrtc.PeerConnection
	out       *webrtc.TrackLocalStaticRTP
	connected chan struct{}
}

func localLeg(ctx context.Context, browser bool) (*linkLeg, error) {
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetRemoteIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetLite(browser)
	var engine webrtc.MediaEngine
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&engine), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	out, err := webrtc.NewTrackLocalStaticRTP(codec, "audio", "link")
	if err != nil {
		pc.Close()
		return nil, err
	}
	sender, err := pc.AddTrack(out)
	if err != nil {
		pc.Close()
		return nil, err
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	leg := &linkLeg{pc, out, make(chan struct{}, 1)}
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			select {
			case leg.connected <- struct{}{}:
			default:
			}
		}
	})
	context.AfterFunc(ctx, func() { _ = pc.Close() })
	return leg, nil
}
func (l *linkLeg) describe(ctx context.Context, offer bool) (*webrtc.SessionDescription, error) {
	var d webrtc.SessionDescription
	var err error
	if offer {
		d, err = l.pc.CreateOffer(nil)
	} else {
		d, err = l.pc.CreateAnswer(nil)
	}
	if err != nil {
		return nil, err
	}
	gathered := webrtc.GatheringCompletePromise(l.pc)
	if err = l.pc.SetLocalDescription(d); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-gathered:
		return l.pc.LocalDescription(), nil
	}
}

// Never mix incoming and outgoing tracks or forward audio to the source leg.
func relayPair(a, b *linkLeg) {
	for _, pair := range [][2]*linkLeg{{a, b}, {b, a}} {
		var bound atomic.Bool
		pair[0].pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			if t.Kind() == webrtc.RTPCodecTypeAudio && bound.CompareAndSwap(false, true) {
				_ = relayOpus(t, pair[1].out)
			}
		})
	}
}

type linkCounts struct {
	sent, received, active, loop, reference atomic.Int64
}

func (c *linkCounts) measure(t *webrtc.TrackRemote) {
	decoder, err := newOpusInput()
	if err != nil {
		return
	}
	defer decoder.close()
	for {
		p, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		frames, err := decoder.decode(p.Payload)
		if err != nil {
			continue
		}
		c.received.Add(1)
		for _, f := range frames {
			var power float64
			for _, s := range f {
				power += float64(s) * float64(s)
			}
			if power < 480*90*90 {
				continue
			}
			c.active.Add(1)
			// Detect the two synthetic reference tones only. Store no samples.
			for _, hz := range []float64{620, 930} {
				coeff := 2 * math.Cos(2*math.Pi*hz/48000)
				var x, y float64
				for _, s := range f {
					x, y = float64(s)+coeff*x-y, x
				}
				if (x*x+y*y-coeff*x*y)*2 > 0.65*480*power {
					if hz == 620 {
						c.loop.Add(1)
					} else {
						c.reference.Add(1)
					}
				}
			}
		}
	}
}

var errLink = errors.New("local audio link stopped")

// RunLocalLink exchanges SDP via private pipes. Only the aggregate counters
// after shutdown may be logged. EOF from the controlling process stops media.
func RunLocalLink(parent context.Context, input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithTimeout(parent, 55*time.Second)
	defer cancel()
	var stats linkCounts
	enc := json.NewEncoder(output)
	frames, err := probeTone(ctx)
	if err != nil {
		return errLink
	}
	web, err := localLeg(ctx, true)
	if err != nil {
		return errLink
	}
	defer web.pc.Close()
	remote, err := localLeg(ctx, false)
	if err != nil {
		return errLink
	}
	defer remote.pc.Close()
	sim, err := localLeg(ctx, false)
	if err != nil {
		return errLink
	}
	defer sim.pc.Close()
	relayPair(web, remote)
	sim.pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { stats.measure(t) })
	for _, pair := range [][2]*linkLeg{{sim, remote}, {remote, sim}} {
		desc, err := pair[0].describe(ctx, pair[0] == sim)
		if err != nil || pair[1].pc.SetRemoteDescription(*desc) != nil {
			return errLink
		}
	}
	if err := connectBrowser(ctx, cancel, input, enc, web, remote, sim); err != nil {
		return err
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	defer func() {
		_ = enc.Encode(map[string]int64{"sent": stats.sent.Load(), "received": stats.received.Load(), "active": stats.active.Load(), "loop": stats.loop.Load(), "reference": stats.reference.Load()})
	}()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			// Two short beeps, followed by two seconds of silence.
			index := i % 200
			if index >= 100 {
				index = 49
			}
			pkt := rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: uint16(i + 1), Timestamp: uint32(960 * (i + 1))}, Payload: frames[index%len(frames)]}
			if sim.out.WriteRTP(&pkt) != nil {
				return errLink
			}
			stats.sent.Add(1)
		}
	}
}

func connectBrowser(ctx context.Context, cancel context.CancelFunc, input io.Reader, enc *json.Encoder, legs ...*linkLeg) error {
	web := legs[0]
	offer, err := web.describe(ctx, true)
	if err != nil || enc.Encode(offer) != nil {
		return errLink
	}
	answer := make(chan webrtc.SessionDescription, 1)
	go func() {
		dec := json.NewDecoder(io.LimitReader(input, 128<<10))
		var d webrtc.SessionDescription
		if dec.Decode(&d) == nil {
			answer <- d
			var stop bool
			_ = dec.Decode(&stop)
		}
		cancel()
	}()
	select {
	case <-ctx.Done():
		return errLink
	case d := <-answer:
		if d.Type != webrtc.SDPTypeAnswer || strings.Contains(d.SDP, "a=candidate:") || web.pc.SetRemoteDescription(d) != nil {
			return errLink
		}
	}
	for _, leg := range legs {
		select {
		case <-ctx.Done():
			return errLink
		case <-leg.connected:
		}
	}
	if enc.Encode(map[string]bool{"ready": true}) != nil {
		return errLink
	}

	return nil
}

func RunLiveLink(parent context.Context, input io.Reader, output io.Writer, c net.Conn) error {
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	live := &livePipe{Conn: c}
	web, err := localLeg(ctx, true)
	if err != nil {
		return errLink
	}
	defer web.pc.Close()
	live.bind(web.pc, cancel)
	enc := json.NewEncoder(output)
	if err = connectBrowser(ctx, cancel, input, enc, web); err != nil {
		return err
	}
	// Wait for the operator to join the pipes after encrypted publication.
	if !live.handshake(false) {
		return errLink
	}
	live.active.Store(true)
	live.relay(ctx, cancel, web.out)
	<-ctx.Done()
	return enc.Encode(map[string]int32{"sent": live.sent.Load(), "received": live.received.Load()})
}

//go:build cgo && libopus

package callaudio

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func pcmTone(index int, hz float64) (frame pcmFrame) {
	for i := range frame {
		phase := float64(index*len(frame)+i) * 2 * math.Pi * hz / 48000
		frame[i] = int16(math.Round(6000 * math.Sin(phase)))
	}
	return frame
}

// Measure tone energy independent of phase, including Opus algorithmic delay.
func amplitude(frames []pcmFrame, hz float64) float64 {
	var x, y float64
	for j, frame := range frames {
		for i, sample := range frame {
			phase := float64(j*len(frame)+i) * 2 * math.Pi * hz / 48000
			s, c := math.Sincos(phase)
			x += float64(sample) * c
			y += float64(sample) * s
		}
	}
	return 2 * math.Hypot(x, y) / float64(len(frames)*480)
}

func capture(e *endpoint) <-chan []byte {
	packets := make(chan []byte, frameCount)
	e.pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		defer close(packets)
		for range frameCount {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			packets <- packet.Payload
		}
	})
	return packets
}

func TestWebRTCToPCMAndBack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	peer, adapter := newEndpoint(t, 111), newEndpoint(t, 111)
	remote, local := capture(peer), capture(adapter)
	encoder, err := newOpusOutput()
	check(t, err)
	defer encoder.close()
	in, err := newOpusInput()
	check(t, err)
	defer in.close()
	reference, err := newOpusInput()
	check(t, err)
	defer reference.close()
	inbound := tone(t, ctx, 440)
	connect(t, ctx, peer, adapter)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var localPCM, remotePCM []pcmFrame
	receive := func(ch <-chan []byte, decoder *opusInput) []pcmFrame {
		t.Helper()
		select {
		case payload := <-ch:
			frames, err := decoder.decode(payload)
			check(t, err)
			if len(frames) != 2 {
				t.Fatalf("expected two PCM frames, got %d", len(frames))
			}
			return frames
		case <-ctx.Done():
			t.Fatal("audio timeout")
			return nil
		}
	}
	for i := range 2 * frameCount {
		<-tick.C
		payload, err := encoder.push(pcmTone(i, 730))
		check(t, err)
		if i%2 == 0 {
			if payload != nil {
				t.Fatal("encoder sent a partial pair")
			}
			continue
		}
		n := i / 2
		h := rtp.Header{Version: 2, Marker: n == 0, SequenceNumber: uint16(100 + n), Timestamp: uint32(960 * (n + 1))}
		check(t, peer.out.WriteRTP(&rtp.Packet{Header: h, Payload: inbound[n]}))
		check(t, adapter.out.WriteRTP(&rtp.Packet{Header: h, Payload: payload}))
		localPCM = append(localPCM, receive(local, in)...)
		remotePCM = append(remotePCM, receive(remote, reference)...)
	}
	for _, tc := range []struct {
		frames      []pcmFrame
		want, other float64
	}{{localPCM, 440, 730}, {remotePCM, 730, 440}} {
		good, bad := amplitude(tc.frames, tc.want), amplitude(tc.frames, tc.other)
		if len(tc.frames) != 100 || good < 500 || good < bad*10 {
			t.Fatalf("audio mismatch at %.0f Hz: wanted %.0f, cross %.0f", tc.want, good, bad)
		}
		t.Logf("%d x 10 ms, %.0f Hz, wanted %.0f, cross %.0f", len(tc.frames), tc.want, good, bad)
	}
}

func TestOpusSessionBoundary(t *testing.T) {
	out, err := newOpusOutput()
	check(t, err)
	_, err = out.push(pcmTone(0, 440))
	check(t, err)
	out.close()
	if _, err = out.push(pcmFrame{}); err == nil || out.waiting || out.first != (pcmFrame{}) {
		t.Fatal("audio retained after close")
	}
	in, err := newOpusInput()
	check(t, err)
	defer in.close()
	for _, invalid := range [][]byte{nil, {0xff}, make([]byte, 65536)} {
		if _, err = in.decode(invalid); err == nil {
			t.Fatal("invalid packet accepted")
		}
	}
}

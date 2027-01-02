package callaudio

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// LiveSocket imports a private, already connected local stream (fd 3).
func LiveSocket() (net.Conn, error) {
	f := os.NewFile(3, "audio")
	if f == nil {
		return nil, os.ErrInvalid
	}
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}
	if _, ok := c.(*net.UnixConn); !ok {
		c.Close()
		return nil, os.ErrInvalid
	}
	return c, nil
}

// Attach carries only control bytes and media over operator-provided stdio.
// An absent, late or disconnected controller must never answer a call.
func Attach() {
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("unix", "/tmp/mautrix-live/relay", time.Second)
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		defer c.Close()
		done := make(chan struct{}, 2)
		copyStream := func(w io.Writer, r io.Reader) { _, _ = io.Copy(w, r); done <- struct{}{} }
		go copyStream(c, os.Stdin)
		go copyStream(os.Stdout, c)
		select {
		case <-done:
		case <-time.After(72 * time.Second):
		}
		return
	}
}

type livePipe struct {
	net.Conn
	active         atomic.Bool
	bound          atomic.Bool
	sent, received atomic.Int32
}

func (l *livePipe) handshake(server bool) bool {
	if l.SetDeadline(time.Now().Add(3*time.Second)) != nil {
		return false
	}
	var b [1]byte
	if server {
		if _, err := l.Write([]byte{'M'}); err != nil {
			return false
		}
		_, err := io.ReadFull(l, b[:])
		return err == nil && b[0] == 'Y'
	}
	if _, err := io.ReadFull(l, b[:]); err != nil || b[0] != 'M' {
		return false
	}
	_, err := l.Write([]byte{'Y'})
	return err == nil
}

// Each stream carries one Opus track. Length 0 is a heartbeat. Strip SSRC,
// CSRC, extensions and all other source-specific transport information.
const maxOpus = 1500

func (l *livePipe) WriteRTP(p *rtp.Packet) error {
	if !l.active.Load() {
		return nil
	}
	n := len(p.Payload)
	if n == 0 || n > maxOpus {
		return errors.New("invalid opus size")
	}
	var b [9 + maxOpus]byte
	binary.BigEndian.PutUint16(b[:2], uint16(n))
	if p.Marker {
		b[2] = 1
	}
	binary.BigEndian.PutUint16(b[3:5], p.SequenceNumber)
	binary.BigEndian.PutUint32(b[5:9], p.Timestamp)
	copy(b[9:], p.Payload)
	if err := l.write(b[:9+n]); err != nil {
		return err
	}
	l.received.Add(1)
	return nil
}

func (l *livePipe) write(b []byte) error {
	if err := l.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	_, err := l.Write(b)
	return err
}
func (l *livePipe) relay(ctx context.Context, cancel context.CancelFunc, out *webrtc.TrackLocalStaticRTP) {
	go func() {
		defer cancel()
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if l.write([]byte{0, 0}) != nil {
					return
				}
			}
		}
	}()
	go func() {
		defer cancel()
		var b [9 + maxOpus]byte
		for ctx.Err() == nil {
			if l.SetReadDeadline(time.Now().Add(2500*time.Millisecond)) != nil {
				return
			}
			if _, err := io.ReadFull(l, b[:2]); err != nil {
				return
			}
			n := int(binary.BigEndian.Uint16(b[:2]))
			if n == 0 {
				continue
			}
			if n > maxOpus {
				return
			}
			if _, err := io.ReadFull(l, b[2:9+n]); err != nil || b[2] > 1 {
				return
			}
			if !l.active.Load() {
				continue
			}
			p := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: b[2] == 1, SequenceNumber: binary.BigEndian.Uint16(b[3:5]), Timestamp: binary.BigEndian.Uint32(b[5:9])}, Payload: b[9 : 9+n]}
			if out.WriteRTP(p) != nil {
				return
			}
			l.sent.Add(1)
		}
	}()
}
func (l *livePipe) bind(pc *webrtc.PeerConnection, cancel context.CancelFunc) {
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		defer cancel()
		if t.Kind() == webrtc.RTPCodecTypeAudio && l.bound.CompareAndSwap(false, true) {
			_ = relayOpus(t, l)
		}
	})
}

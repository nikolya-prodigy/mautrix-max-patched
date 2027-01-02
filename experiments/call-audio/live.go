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
	reason         atomic.Pointer[string]
}

func (l *livePipe) mark(reason string) {
	l.reason.CompareAndSwap(nil, &reason)
}
func (l *livePipe) stopped() string {
	if s := l.reason.Load(); s != nil {
		return *s
	}
	return ""
}
func (l *livePipe) readError(err error) {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		l.mark("link_timeout")
	} else {
		l.mark("link_eof")
	}
}
func (l *livePipe) handshake(server bool) bool {
	wait := 3 * time.Second
	if !server {
		wait = 12 * time.Second
	}
	if l.SetDeadline(time.Now().Add(wait)) != nil {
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
	// An RTP padding-only packet carries no Opus and is not a hangup.
	if n == 0 {
		return nil
	}
	if n > maxOpus {
		l.mark("oversize")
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
		l.mark("link_write")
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
					l.mark("link_write")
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
				l.mark("link_eof")
				return
			}
			if _, err := io.ReadFull(l, b[:2]); err != nil {
				l.readError(err)
				return
			}
			n := int(binary.BigEndian.Uint16(b[:2]))
			if n == 0 {
				continue
			}
			if n > maxOpus {
				l.mark("link_frame")
				return
			}
			if _, err := io.ReadFull(l, b[2:9+n]); err != nil {
				l.readError(err)
				return
			}
			if b[2] > 1 {
				l.mark("link_frame")
				return
			}
			if !l.active.Load() {
				continue
			}
			p := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: b[2] == 1, SequenceNumber: binary.BigEndian.Uint16(b[3:5]), Timestamp: binary.BigEndian.Uint32(b[5:9])}, Payload: b[9 : 9+n]}
			if out.WriteRTP(p) != nil {
				l.mark("track_write")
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
			l.mark("track_end")
		} else {
			l.mark("extra_track")
		}
	})
}

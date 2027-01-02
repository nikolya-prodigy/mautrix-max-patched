package bridge

import (
	"context"
	"io"
	"net"
	"os"
	"time"
)

// Only the operator's process in this temporary container can attach. Never
// reuse an existing directory or expose a TCP endpoint.
const liveDir = "/tmp/mautrix-live"

func (u *User) liveReady(p *pendingCall, claim bool) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if p == nil || !p.live || !p.ringProbe || p.claimed || p.audio == nil || p.notice == "" ||
		!AppConfig.MAX.LiveAudioProbe || !AppConfig.MAX.AudioProbe || !u.ringProbeEnabled() ||
		string(p.room) != AppConfig.MAX.RingProbeRoom || u.pendingCall != p || p.ctx.Err() != nil ||
		time.Since(p.audioOffered) >= callReplyWindow || !u.callRoomMatchesLocked(p) ||
		u.PortalRooms[p.viewer^p.peer] != p.room || u.PortalChatTypes[p.viewer^p.peer] != "DIALOG" {
		return false
	}
	if claim {
		p.claimed = true
	}
	return true
}

func (u *User) runLive(p *pendingCall) {
	defer u.finishCall(p)
	if !u.liveReady(p, false) || os.Mkdir(liveDir, 0700) != nil {
		return
	}
	defer os.Remove(liveDir)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: liveDir + "/relay", Net: "unix"})
	if err != nil {
		return
	}
	defer l.Close()
	stop := context.AfterFunc(p.ctx, func() { l.Close() })
	defer stop()
	deadline := p.audioOffered.Add(callReplyWindow)
	if l.SetDeadline(deadline) != nil {
		return
	}
	conn, err := l.AcceptUnix()
	if err != nil {
		return
	}
	l.Close()
	defer conn.Close()
	closeConn := context.AfterFunc(p.ctx, func() { conn.Close() })
	defer closeConn()
	authorized := func() bool {
		actual, err := requiredRoomRecipient(p.ctx, p.room)
		return err == nil && actual == u.MXID && linkedSenderDM(p.ctx, p.room, u.MXID)
	}
	if !authorized() || !u.liveReady(p, false) || conn.SetDeadline(deadline) != nil {
		return
	}
	if _, err = conn.Write([]byte{'R'}); err != nil {
		return
	}
	callProbeLog.Print("live=offered")
	var ack [1]byte
	if _, err = io.ReadFull(conn, ack[:]); err != nil || ack[0] != 'A' || !u.liveReady(p, true) {
		return
	}
	if !authorized() || !u.currentAudioProbe(p) || !time.Now().Before(deadline) {
		return
	}
	file, err := conn.File()
	if err != nil {
		return
	}
	defer file.Close()
	p.media = file
	callProbeLog.Print("live=answered")
	err = p.audio(p.ctx)
	callProbeLog.Printf("live=finished confirmed=%t", err == nil)
}

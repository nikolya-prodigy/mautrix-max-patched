package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// The diagnostic worker exists only in the temporary test container. It
// receives ephemeral credentials through stdin. No raw child output is logged.
const audioProbePath = "/usr/local/bin/max-audio-probe"

type audioSecrets struct {
	Endpoint     string `json:"wse"`
	Token        string `json:"tkn"`
	Turn         string `json:"trne"`
	TurnUser     string `json:"trnu"`
	TurnPassword string `json:"trnp"`
}
type audioReport struct {
	Stage                               string
	Accepted, Offer, Connected          bool
	LocalICE, RemoteICE, Sent, Received int
}

func (r audioReport) valid() bool {
	switch r.Stage {
	case "endpoint", "tone", "dial", "hello", "identity", "turn", "setup", "accept", "waiting", "binding", "unexpected_peer", "unbound", "invalid", "offer", "answer", "ice", "audio", "complete":
		return true
	}
	return false
}

func prepareAudioProbe(p *pendingCall, vcp string) func(context.Context) error {
	if !p.ringProbe || p.portalService != "" || !AppConfig.MAX.AudioProbe {
		return nil
	}
	var s audioSecrets
	if decodeVCP(vcp, &s) != nil || s.Endpoint == "" || s.Token == "" {
		callProbeLog.Print("audio=configuration")
		return nil
	}
	if st, err := os.Lstat(audioProbePath); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Mode().Perm()&0111 == 0 {
		callProbeLog.Print("audio=worker_missing")
		return nil
	}
	return p.client.PrepareAudioProbe(p.viewer, p.conversation, func(ctx context.Context, uid string) bool {
		input, err := json.Marshal(map[string]string{
			"UID": uid, "Conversation": p.conversation, "Viewer": strconv.FormatInt(p.viewer, 10),
			"Caller": strconv.FormatInt(p.peer, 10), "Endpoint": s.Endpoint, "Token": s.Token,
			"Turn": s.Turn, "TurnUser": s.TurnUser, "TurnPassword": s.TurnPassword,
		})
		if err != nil {
			return false
		}
		defer clear(input)
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, audioProbePath)
		cmd.Env = []string{"LANG=C", "PATH=/usr/bin:/bin"}
		cmd.Stdin = bytes.NewReader(input)
		cmd.WaitDelay = time.Second
		var out bytes.Buffer
		cmd.Stdout = &out
		var r audioReport
		if cmd.Run() != nil || out.Len() > 512 || json.Unmarshal(out.Bytes(), &r) != nil || !r.valid() {
			callProbeLog.Print("audio=interrupted")
			return false
		}
		callProbeLog.Printf("audio=%s accepted=%t offer=%t connected=%t local=%d remote=%d sent=%d received=%d", r.Stage, r.Accepted, r.Offer, r.Connected, r.LocalICE, r.RemoteICE, r.Sent, r.Received)
		return r.Accepted || r.Connected
	})
}

func (u *User) claimAudioProbe(evt *event.Event) *pendingCall {
	if evt == nil || u == nil || !AppConfig.MAX.AudioProbe || !u.ringProbeEnabled() || evt.ID == "" || evt.Type != event.EventMessage ||
		evt.Sender != u.MXID || evt.StateKey != nil || string(evt.RoomID) != AppConfig.MAX.RingProbeRoom || !evt.Mautrix.WasEncrypted || evt.Mautrix.ForwardedKeys ||
		evt.Mautrix.TrustState < id.TrustStateCrossSignedTOFU || evt.Mautrix.TrustSource == nil || evt.Mautrix.TrustSource.UserID != u.MXID ||
		evt.Mautrix.TrustSource.DeviceID == "" || evt.Mautrix.TrustSource.Deleted {
		return nil
	}
	msg := evt.Content.AsMessage()
	if msg.MsgType != event.MsgText || msg.NewContent != nil || evt.Content.Raw["m.new_content"] != nil ||
		!strings.EqualFold(cleanMatrixReplyBody(strings.TrimSpace(msg.Body)), "!тестзвука") ||
		msg.RelatesTo == nil || msg.RelatesTo.InReplyTo == nil || msg.RelatesTo.Type == event.RelReplace {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.pendingCall
	now := time.Now()
	if p == nil || p.audio == nil || !p.ringProbe || p.claimed || p.ctx.Err() != nil ||
		p.room != evt.RoomID || p.notice == "" || msg.RelatesTo.InReplyTo.EventID != p.notice ||
		!u.callRoomMatchesLocked(p) || u.PortalRooms[p.viewer^p.peer] != p.room || u.PortalChatTypes[p.viewer^p.peer] != "DIALOG" ||
		now.Sub(p.audioOffered) >= callReplyWindow || evt.Timestamp < p.audioOffered.UnixMilli()-1000 ||
		evt.Timestamp < now.UnixMilli()-10000 || evt.Timestamp > now.UnixMilli()+3000 {
		return nil
	}
	p.claimed = true
	return p
}

func handleAudioProbe(ctx context.Context, u *User, evt *event.Event, body string) bool {
	if !strings.EqualFold(cleanMatrixReplyBody(strings.TrimSpace(body)), "!тестзвука") {
		return false
	}
	p := u.claimAudioProbe(evt)
	if p == nil {
		if u != nil && u.ringProbeEnabled() && string(evt.RoomID) == AppConfig.MAX.RingProbeRoom {
			callProbeLog.Print("audio=not_bound")
			sendEncryptedNotice(ctx, evt.RoomID, "Нет подтверждённого теста. Ответьте на текущее уведомление о звонке с доверенного устройства.")
		}
		return true
	}
	go func() {
		defer u.finishCall(p)
		if !u.currentAudioProbe(p) {
			return
		}
		actual, err := requiredRoomRecipient(p.ctx, p.room)
		if err != nil || actual != u.MXID || !linkedSenderDM(p.ctx, p.room, u.MXID) || !u.currentAudioProbe(p) {
			return
		}
		callProbeLog.Print("audio=authorized")
		err = p.audio(p.ctx)
		callProbeLog.Printf("audio_finished=%t", err == nil)
	}()
	return true
}
func (u *User) currentAudioProbe(p *pendingCall) bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.pendingCall == p && p.ctx.Err() == nil && p.claimed && p.audio != nil && u.callRoomMatchesLocked(p) &&
		u.ringProbeEnabled() && AppConfig.MAX.AudioProbe && string(p.room) == AppConfig.MAX.RingProbeRoom
}

package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"math/big"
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
	Stop                                string
	MediaMS                             int64
	Stage                               string
	Accepted, Offer, Connected          bool
	LocalICE, RemoteICE, Sent, Received int
}

func (r audioReport) valid() bool {
	switch r.Stop {
	case "", "timer", "link_timeout", "link_eof", "oversize", "link_write", "link_frame", "track_write", "track_end", "extra_track", "ice_lost", "handshake", "ws_closed", "max_hangup", "roster_changed":
	default:
		return false
	}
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
		limit := 15 * time.Second
		if p.live {
			if p.media == nil {
				return false
			}
			limit = 32 * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		cmd := exec.CommandContext(ctx, audioProbePath)
		if p.live {
			cmd.Args = append(cmd.Args, "live")
			cmd.ExtraFiles = []*os.File{p.media}
		}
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
		callProbeLog.Printf("audio=%s accepted=%t offer=%t connected=%t local=%d remote=%d sent=%d received=%d media_ms=%d stop=%s", r.Stage, r.Accepted, r.Offer, r.Connected, r.LocalICE, r.RemoteICE, r.Sent, r.Received, r.MediaMS, r.Stop)
		return r.Accepted || r.Connected
	})
}

// A per-call number is an alternative to Matrix reply metadata, never a
// substitute for the authenticated sender, trusted device or room checks.
func newAudioCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return ""
	}
	return strconv.FormatInt(100000+n.Int64(), 10)
}

func audioCommand(body string) []string {
	fields := strings.Fields(cleanMatrixReplyBody(strings.TrimSpace(body)))
	if len(fields) == 0 || !strings.EqualFold(fields[0], "!тестзвука") {
		return nil
	}
	return fields
}

const (
	audioInactive  = "Нет активного тестового звонка в этом чате."
	audioUntrusted = "Мост не смог подтвердить устройство отправителя. Вызов не принят."
	audioExpired   = "Прошло больше 30 секунд. Мост не принял вызов."
	audioMissing   = "Нужен номер из текущего уведомления. Отправьте строку с командой и номером целиком или ответьте с цитатой."
	audioMismatch  = "Номер или цитата не относятся к текущему звонку. Проверьте последнее уведомление."
	audioOld       = "Сообщение пришло с задержкой или время события неверно. Вызов не принят."
	audioEdited    = "Отправьте команду новым сообщением без редактирования."
	audioClaimed   = "Команда для этого вызова уже принята."
)

func (u *User) claimAudioProbe(evt *event.Event) (*pendingCall, string) {
	if evt == nil || u == nil || !AppConfig.MAX.AudioProbe || !u.ringProbeEnabled() ||
		evt.Sender != u.MXID || string(evt.RoomID) != AppConfig.MAX.RingProbeRoom {
		return nil, audioInactive
	}
	if evt.ID == "" || evt.Type.Type != event.EventMessage.Type || evt.StateKey != nil ||
		!evt.Mautrix.WasEncrypted || evt.Mautrix.ForwardedKeys ||
		evt.Mautrix.TrustState < id.TrustStateCrossSignedTOFU || evt.Mautrix.TrustSource == nil ||
		evt.Mautrix.TrustSource.UserID != u.MXID || evt.Mautrix.TrustSource.DeviceID == "" ||
		evt.Mautrix.TrustSource.Deleted {
		return nil, audioUntrusted
	}
	msg := evt.Content.AsMessage()
	rel := msg.RelatesTo
	if msg.MsgType != event.MsgText || msg.NewContent != nil || evt.Content.Raw["m.new_content"] != nil ||
		(rel != nil && rel.Type == event.RelReplace) {
		return nil, audioEdited
	}
	fields := audioCommand(msg.Body)
	if len(fields) == 0 || len(fields) > 2 {
		return nil, audioMissing
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.pendingCall
	now := time.Now()
	if p == nil || p.live || p.audio == nil || !p.ringProbe || p.ctx.Err() != nil ||
		p.room != evt.RoomID || p.notice == "" || !u.callRoomMatchesLocked(p) ||
		u.PortalRooms[p.viewer^p.peer] != p.room || u.PortalChatTypes[p.viewer^p.peer] != "DIALOG" {
		return nil, audioInactive
	}
	if p.claimed {
		return nil, audioClaimed
	}
	if now.Sub(p.audioOffered) >= callReplyWindow {
		return nil, audioExpired
	}
	if evt.Timestamp < p.audioOffered.UnixMilli()-1000 || evt.Timestamp < now.UnixMilli()-10000 ||
		evt.Timestamp > now.UnixMilli()+3000 {
		return nil, audioOld
	}
	quoted := rel != nil && rel.InReplyTo != nil
	if quoted && rel.InReplyTo.EventID != p.notice {
		return nil, audioMismatch
	}
	if len(fields) == 2 {
		if p.audioCode == "" || fields[1] != p.audioCode {
			return nil, audioMismatch
		}
	} else if !quoted {
		return nil, audioMissing
	}
	p.claimed = true
	return p, ""
}

func handleAudioProbe(ctx context.Context, u *User, evt *event.Event, body string) bool {
	if audioCommand(body) == nil {
		return false
	}
	p, reason := u.claimAudioProbe(evt)
	if p == nil {
		if evt != nil && u != nil && u.MXID == evt.Sender && AppConfig.MAX.AudioProbe && u.ringProbeEnabled() && string(evt.RoomID) == AppConfig.MAX.RingProbeRoom {
			callProbeLog.Print("audio=not_bound")
			sendEncryptedNotice(ctx, evt.RoomID, reason)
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

package bridge

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// A terminal event can race or precede the ringing push on another goroutine.
type closedCallKey struct {
	owner        id.UserID
	viewer       int64
	conversation string
}

var closedCalls = cache.NewTTLCache[closedCallKey, bool](256, 2*time.Minute)

const callReplyWindow = 30 * time.Second

func recentCallTime(raw any) bool {
	if raw == nil {
		return true
	}
	stamp := parseMaxInt64(raw)
	if stamp < 1e12 {
		stamp *= 1000
	}
	age := time.Since(time.UnixMilli(stamp))
	return age >= -5*time.Second && age < callReplyWindow
}

// One short-lived action per login. All mutable fields are protected by u.mu.
// There is intentionally no lookup by caller name, chat number or "last call".
type pendingCall struct {
	conversation    string
	viewer, peer    int64
	client          *maxgo.Client
	room            id.RoomID
	notice          id.EventID
	ctx             context.Context
	cancel          context.CancelFunc
	decline         func(context.Context) error
	claimed         bool
	ringProbe       bool
	portalService   string
	rtcEvent        id.EventID
	observedDecline bool
	portalAnswered  bool
	portalSentAt    int64
	declineRequest  chan struct{}
	audio           func(context.Context) error
	audioOffered    time.Time
	audioCode       string
	live            bool
	media           *os.File // accessed only by the live probe goroutine
}

func (u *User) callDeclineEnabled() bool {
	return u != nil && u.MXID != "" && AppConfig.MAX.ExperimentalCallDeclineFor == string(u.MXID) &&
		(AppConfig.MAX.CallProbeFor == "" || time.Now().Before(AppConfig.MAX.CallProbeUntil)) &&
		AppConfig.Bridge.Encryption.Require && AppConfig.Sync.ManualPortals
}

func (u *User) callRoomMatchesLocked(p *pendingCall) bool {
	if !u.IsAuthed || p.client == nil || p.client != u.MaxClient || p.viewer != u.MaxViewerID ||
		p.peer <= 0 || p.peer == p.viewer || p.peer == MaxSystemBotUserID || p.room == "" {
		return false
	}
	cid := p.viewer ^ p.peer
	if _, service := u.serviceContacts.Load(p.peer); service || u.PortalIgnored[cid] || u.dialogPeer(cid, p.viewer) != p.peer {
		return false
	}
	if typ := u.PortalChatTypes[cid]; typ != "" && typ != "DIALOG" {
		return false
	}
	room := u.PortalRooms[cid]
	if room == "" {
		room = u.ControlRoomID
	}
	return p.room == room
}

// Do not mistake a malformed group id for a missing DM id. When MAX
// omits both fields require a real signaling configuration as well.
func validCallChat(data map[string]any, chat int64) bool {
	if chat < 0 {
		return false
	}
	seen := false
	for _, field := range []string{"chatId", "cid"} {
		value, ok := data[field]
		if !ok || value == nil {
			continue
		}
		seen = true
		var n int64
		switch v := value.(type) {
		case *maxgo.MaxExtValue:
			if v == nil {
				return false
			}
			n = v.Value
		case maxgo.MaxExtValue:
			n = v.Value
		default:
			var err error
			n, err = strconv.ParseInt(parseMaxString(value), 10, 64)
			if err != nil {
				return false
			}
		}
		if n != 0 && n != chat {
			return false
		}
	}
	if seen {
		return true
	}
	vcp, _ := data["vcp"].(string)
	shape, err := inspectVCP(vcp)
	return err == nil && shape.signaling && shape.token
}

func (u *User) offerCallDecline(c callNotice, room id.RoomID) *pendingCall {
	ring := u.ringProbeEnabled() && string(room) == AppConfig.MAX.RingProbeRoom && !c.video
	if !maxgo.IsCallConversationID(c.conversation) || c.missed || c.chat < 0 || (!ring && !u.callDeclineEnabled()) {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if c.chat != 0 && c.chat != u.MaxViewerID^c.caller {
		return nil
	}
	p := &pendingCall{conversation: c.conversation, viewer: u.MaxViewerID, client: u.MaxClient, room: room, peer: c.caller}
	if _, closed := closedCalls.Load(closedCallKey{u.MXID, p.viewer, strings.ToLower(p.conversation)}); closed || !u.callRoomMatchesLocked(p) {
		return nil
	}
	if ring {
		// Bind the opt-in action to this MAX connection before publishing a ring.
		cid := p.viewer ^ p.peer
		if u.ringProbeUsed || room == u.ControlRoomID || u.PortalRooms[cid] != room || u.PortalChatTypes[cid] != "DIALOG" {
			return nil
		}
		p.ringProbe = true
		p.portalService = AppConfig.MAX.PortalRingService
		if p.portalService != "" && AppConfig.MAX.PortalRingDecline {
			p.decline = p.client.PrepareCallDecline(p.viewer, p.conversation)
			if p.decline == nil {
				return nil
			}
			p.declineRequest = make(chan struct{}, 1)
		}
		if AppConfig.MAX.AudioProbe {
			p.audio = prepareAudioProbe(p, c.audioVCP)
			if p.audio == nil {
				return nil
			}
			p.live = AppConfig.MAX.LiveAudioProbe
			if !p.live {
				p.audioCode = newAudioCode()
				if p.audioCode == "" {
					return nil
				}
			}
			p.audioOffered = time.Now()
		}
		u.ringProbeUsed = true
	} else {
		p.decline = p.client.PrepareCallDecline(p.viewer, p.conversation)
		if p.decline == nil {
			return nil
		}
	}
	u.clearPendingCallLocked()
	deadline := time.Now().Add(callReplyWindow)
	if p.live {
		deadline = deadline.Add(39 * time.Second)
	} else if p.audio != nil {
		deadline = deadline.Add(20 * time.Second)
	}
	if ring && AppConfig.MAX.CallProbeUntil.Before(deadline) {
		deadline = AppConfig.MAX.CallProbeUntil
	}
	p.ctx, p.cancel = context.WithDeadline(context.Background(), deadline)
	u.pendingCall = p
	context.AfterFunc(p.ctx, func() { u.finishCall(p) })
	return p
}

func (u *User) clearPendingCallLocked() {
	if p := u.pendingCall; p != nil {
		if p.ringProbe && (p.notice != "" || p.portalService != "") {
			callProbeLog.Print("ring=stop")
		}
		u.pendingCall = nil
		p.cancel()
	}
}

func (u *User) finishCall(p *pendingCall) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pendingCall == p {
		u.clearPendingCallLocked()
	}
}

func (u *User) bindCall(p *pendingCall, notice id.EventID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if p.portalService == "" && u.pendingCall == p && p.notice == "" && notice != "" && p.ctx.Err() == nil {
		if p.ringProbe {
			if !u.ringProbeEnabled() || !u.callRoomMatchesLocked(p) {
				u.clearPendingCallLocked()
				return
			}
			if p.audio != nil {
				callProbeLog.Print("audio=ready")
			} else {
				callProbeLog.Print("ring=start")
			}
		}
		p.notice = notice
		if p.live {
			go u.runLive(p)
		}
	}
}

func (u *User) endCallFromData(data map[string]any) {
	conversation, _ := data["conversationId"].(string)
	if (!u.callDeclineEnabled() && !u.ringProbeEnabled()) || !maxgo.IsCallConversationID(conversation) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	closedCalls.Store(closedCallKey{u.MXID, u.MaxViewerID, strings.ToLower(conversation)}, true)
	if p := u.pendingCall; p != nil && strings.EqualFold(p.conversation, conversation) {
		active := !p.claimed && p.ctx.Err() == nil
		if active && p.ringProbe && (p.notice != "" || p.portalService != "") {
			callProbeLog.Print("ring=remote_end")
		}
		u.clearPendingCallLocked()
		if u.callProbeEnabled() {
			callProbeLog.Printf("remote_end=true cancelled_active=%t", active)
		}
	}
}

func (u *User) claimCall(evt *event.Event) *pendingCall {
	if !u.callDeclineEnabled() || evt.Sender != u.MXID || !evt.Mautrix.WasEncrypted || evt.Type != event.EventMessage {
		return nil
	}
	msg := evt.Content.AsMessage()
	if msg.MsgType != event.MsgText || msg.NewContent != nil || evt.Content.Raw["m.new_content"] != nil ||
		msg.RelatesTo == nil || msg.RelatesTo.Type == event.RelReplace || msg.RelatesTo.InReplyTo == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.pendingCall
	if p == nil || p.ringProbe || p.claimed || p.ctx.Err() != nil || p.room != evt.RoomID || p.notice == "" ||
		p.notice != msg.RelatesTo.InReplyTo.EventID || !u.callRoomMatchesLocked(p) {
		return nil
	}
	p.claimed = true
	return p
}

func handleCallDecline(ctx context.Context, u *User, evt *event.Event, body string) bool {
	if u == nil || u.MXID == "" || AppConfig.MAX.ExperimentalCallDeclineFor != string(u.MXID) || !strings.EqualFold(cleanMatrixReplyBody(strings.TrimSpace(body)), "!отклонить") {
		return false
	}
	if !u.callDeclineEnabled() {
		sendEncryptedNotice(ctx, evt.RoomID, "Отклонение вызовов выключено. Используйте MAX.")
		return true
	}
	p := u.claimCall(evt)
	if p == nil {
		sendEncryptedNotice(ctx, evt.RoomID, "Не удалось определить активный вызов. В течение 30 секунд после начала звонка выберите «Ответить» на уведомлении о нём и отправьте\n!Отклонить")
		return true
	}
	err := p.decline(p.ctx)
	if u.callProbeEnabled() {
		callProbeLog.Printf("decline_ack=%t", err == nil)
	}
	u.finishCall(p)
	if err != nil {
		sendEncryptedNotice(ctx, evt.RoomID, "Не удалось подтвердить отклонение звонка. Проверьте вызов в MAX.")
	} else {
		sendEncryptedNotice(ctx, evt.RoomID, "MAX принял запрос на отклонение звонка.")
	}
	return true
}

package bridge

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type callNotice struct {
	chat, caller  int64
	key           string
	video, missed bool
	conversation  string
	audioVCP      string
}

type callNoticeKey struct {
	owner        id.UserID
	viewer, chat int64
	key          string
	missed       bool
}

// MAX may repeat a push or send the same missed call as a message.
var recentCalls = cache.NewTTLCache[callNoticeKey, bool](4096, 5*time.Minute)

func callKey(data map[string]any) string {
	for _, field := range []string{"conversationId", "callId"} {
		v := parseMaxString(data[field])
		if n, ok := data[field].(*maxgo.MaxExtValue); ok && n != nil {
			v = fmt.Sprint(n.Value)
		}
		if v != "" && v != "0" {
			return v
		}
	}
	return ""
}

func isVideoCall(data map[string]any) bool {
	return data["video"] == true || strings.EqualFold(parseMaxString(data["callType"]), "VIDEO") || strings.EqualFold(parseMaxString(data["type"]), "VIDEO")
}

func isMissedCall(status string) bool {
	switch status {
	case "MISSED", "MISSED_CALL", "CANCEL", "CANCELED", "CANCELLED":
		return true
	}
	return false
}

// A call may be nested inside a notification with routing metadata at the top level.
func parseIncomingCall(pkt *maxgo.Packet) (callNotice, bool) {
	if pkt == nil || pkt.Cmd != 0 {
		return callNotice{}, false
	}
	data, ok := pkt.Payload.(map[string]any)
	if !ok {
		return callNotice{}, false
	}
	if data["outgoing"] == true {
		return callNotice{}, false
	}
	if nested, ok := data["call"].(map[string]any); ok {
		if nested["outgoing"] == true {
			return callNotice{}, false
		}
		data = maps.Clone(data)
		maps.Copy(data, nested)
	}
	c := callNotice{chat: parseMaxInt64(data["chatId"]), key: callKey(data), video: isVideoCall(data)}
	if c.chat == 0 {
		c.chat = parseMaxInt64(data["cid"])
	}
	if isGroupChatType(parseMaxString(data["chatType"])) || isGroupChatType(parseMaxString(data["type"])) {
		if c.chat == 0 {
			return callNotice{}, false
		}
		if c.chat > 0 {
			c.chat = -c.chat
		}
	}
	for _, k := range []string{"callerId", "userId", "sender"} {
		c.caller = parseMaxInt64(data[k])
		if c.caller != 0 {
			break
		}
	}
	status := strings.ToUpper(parseMaxString(data["hangupType"]))
	if status == "" {
		status = strings.ToUpper(parseMaxString(data["status"]))
	}
	if status == "" {
		status = strings.ToUpper(parseMaxString(data["event"]))
	}
	c.missed = isMissedCall(status)
	if !c.missed {
		switch status {
		case "", "START", "STARTED", "CALL_START", "INCOMING", "INCOMING_CALL", "RINGING", "INVITE":
		default:
			return callNotice{}, false
		}
	}
	// The web push may omit chatId, encode zero as an extension, or
	// supply the DM id. The owner-specific check happens before binding.
	conversation, _ := data["conversationId"].(string)
	if !c.missed && c.caller > 0 && recentCallTime(data["time"]) && validCallChat(data, c.chat) &&
		parseMaxInt64(data["callerId"]) == c.caller && maxgo.IsCallConversationID(conversation) &&
		(data["type"] == "AUDIO" || data["type"] == "VIDEO") {
		c.conversation = conversation
		if AppConfig.MAX.AudioProbe && !c.video {
			c.audioVCP, _ = data["vcp"].(string)
		}
		c.key = strings.ToLower(conversation)
	}
	return c, c.caller > 0 || c.chat != 0
}

// Use only the receiving login's state. Never join a room, fetch participants
// or look up a globally shared address book while handling a call.
func (u *User) routeCall(c callNotice) (id.RoomID, string) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	viewer := u.MaxViewerID
	if !u.IsAuthed || viewer <= 0 || c.caller == viewer || c.caller < 0 {
		return "", ""
	}
	if c.chat == 0 && c.caller > 0 {
		c.chat = viewer ^ c.caller
	}
	if c.chat == 0 || c.chat == viewer || u.PortalIgnored[c.chat] {
		return "", ""
	}
	kind := u.PortalChatTypes[c.chat]
	direct := c.chat > 0 && !isGroupChatType(kind)
	room := u.PortalRooms[c.chat]
	if direct {
		if c.caller == 0 && kind == "" && room == "" {
			return "", ""
		}
		peer := u.dialogPeer(c.chat, viewer)
		if c.caller > 0 && c.caller != peer {
			return "", ""
		}
		c.caller = peer
	}
	fallback := room == ""
	if fallback {
		if AppConfig.Sync.ManualPortals {
			if !direct || (kind != "" && kind != "DIALOG") || c.caller == MaxSystemBotUserID {
				return "", ""
			}
			if _, service := u.serviceContacts.Load(c.caller); service {
				return "", ""
			}
		}
		room = u.ControlRoomID
		if room == "" {
			return "", ""
		}
	}
	if c.key != "" {
		key := callNoticeKey{u.MXID, viewer, c.chat, c.key, c.missed}
		if _, duplicate := recentCalls.LoadOrStore(key, true); duplicate {
			return "", ""
		}
	}
	kindLabel := "аудиозвонок"
	if c.video {
		kindLabel = "видеозвонок"
	}
	action := "Входящий"
	if c.missed {
		action = "Пропущенный"
	}
	body := fmt.Sprintf("%s %s в MAX", action, kindLabel)
	if fallback || !direct {
		name := u.privateContact(c.caller).name
		if direct && missingChatTitle(name) {
			name = u.PortalTitles[c.chat]
		}
		if missingChatTitle(name) && c.caller > 0 {
			name = fmt.Sprintf("Пользователь %d", c.caller)
		}
		if name != "" {
			body += "\nОт: " + strings.Join(strings.Fields(name), " ")
		}
	}
	if !c.missed {
		body += "\nПринять звонок можно в приложении MAX или на web.max.ru."
	}
	return room, body
}

func (u *User) notifyCall(ctx context.Context, c callNotice) {
	room, body := u.routeCall(c)
	probe := u.callProbeEnabled()
	if probe {
		callProbeLog.Printf("routed=%t control=%t missed=%t", room != "", room != "" && room == u.GetControlRoom(), c.missed)
	}
	if room == "" {
		return
	}
	// m.text can trigger mobile notifications, unlike a bot notice.
	content := event.MessageEventContent{MsgType: event.MsgText, Body: body}
	offer := u.offerCallDecline(c, room)
	// Do not wake the push client with an encrypted text immediately before
	// the RTC notification. Keep the text as a fallback for setup failures.
	if offer != nil && offer.portalService != "" {
		go u.runPortalRing(offer, content)
		return
	}
	if offer == nil && !probe {
		sendE2EEEvent(ctx, room, content)
		return
	}
	if offer != nil && offer.live {
		content.Body = "Входящий аудиозвонок в MAX. Для разговора ответьте на звонок в личном чате MAX Call Test. После ответа мост передаст звук в обе стороны до 30 секунд."
	} else if offer != nil && offer.audio != nil {
		content.Body = "Входящий аудиозвонок в MAX. Тест звука.\nЧтобы мост принял звонок и отправил короткие сигналы в MAX, отправьте эту строку в чат в течение 30 секунд. Цитата не нужна.\n\n!Тестзвука " + offer.audioCode + "\n\nТест займёт до 15 секунд. Голоса в Matrix не будет."
	} else if offer != nil && !offer.ringProbe {
		content.Body += "\nЧтобы сбросить звонок, выберите «Ответить» на этом сообщении и в течение 30 секунд отправьте команду\n!Отклонить"
	}
	resp, err := sendRequiredEvent(ctx, room, event.EventMessage, content, 0)
	sent := err == nil && resp != nil && resp.EventID != ""
	if probe {
		callProbeLog.Printf("sent=%t actionable=%t", sent, offer != nil)
	}
	if offer != nil {
		if sent {
			u.bindCall(offer, resp.EventID)
		} else {
			u.finishCall(offer)
		}
	}
}

func handleOpcodeIncomingCall(ctx context.Context, u *User, pkt *maxgo.Packet) {
	if u == nil || pkt == nil || pkt.Cmd != 0 {
		return
	}
	c, ok := parseIncomingCall(pkt)
	u.probeIncomingCall(pkt, c, ok)
	if !ok || c.missed {
		data, _ := pkt.Payload.(map[string]any)
		u.endCallFromData(data)
		if nested, _ := data["call"].(map[string]any); nested != nil {
			u.endCallFromData(nested)
		}
	}
	if ok {
		u.notifyCall(ctx, c)
	}
}

// Some clients deliver only the final CALL attachment. Only live, incoming
// missed calls in unopened DMs should be forwarded to the control room.
func (u *User) missedDMCall(cid int64, payload map[string]any) (callNotice, bool) {
	msg, _ := payload["message"].(map[string]any)
	items, _ := msg["attaches"].([]any)
	for _, raw := range items {
		att, _ := raw.(map[string]any)
		if att["_type"] != "CALL" || !isMissedCall(strings.ToUpper(parseMaxString(att["hangupType"]))) {
			continue
		}
		if !u.isNewIncomingDM(cid, payload) {
			break
		}
		key := callKey(att)
		if key == "" {
			key = "message:" + parseMaxString(msg["id"])
		}
		return callNotice{chat: cid, caller: parseMaxInt64(msg["sender"]), key: key, video: isVideoCall(att), missed: true}, true
	}
	return callNotice{}, false
}

func callSummary(att map[string]any) string {
	kind := "Аудио"
	if isVideoCall(att) {
		kind = "Видео"
	}
	duration := parseMaxInt64(att["duration"])
	switch strings.ToUpper(parseMaxString(att["hangupType"])) {
	case "REJECTED":
		return "<b>Вызов отклонён</b><br/>" + kind
	case "CANCEL", "CANCELED", "CANCELLED":
		return "<b>Вызов отменён</b><br/>" + kind
	case "MISSED", "MISSED_CALL":
		return "<b>Пропущенный вызов</b><br/>" + kind
	}
	if duration <= 0 {
		return "<b>Вызов завершён</b><br/>" + kind
	}
	dur := fmt.Sprintf("%d сек", duration)
	if duration >= 60 {
		dur = fmt.Sprintf("%d мин %d сек", duration/60, duration%60)
	}
	return fmt.Sprintf("<b>Звонок</b><br/>%s (длительность: %s)", kind, dur)
}

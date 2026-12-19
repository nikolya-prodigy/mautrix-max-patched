package bridge

import (
	"context"
	"fmt"
	"log"

	"maunium.net/go/mautrix/id"
	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

// handleOpcodeIncomingCall handles incoming call push notifications (Opcode 137).
func handleOpcodeIncomingCall(ctx context.Context, u *User, pkt *maxgo.Packet) {
	if u == nil {
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}

	sourceMap := payloadMap
	if nestedCall, ok := payloadMap["call"].(map[string]interface{}); ok {
		sourceMap = nestedCall
	}

	chatID := parseMaxInt64(sourceMap["chatId"])
	if chatID == 0 {
		chatID = parseMaxInt64(sourceMap["cid"])
	}

	callerID := parseMaxInt64(sourceMap["callerId"])
	if callerID == 0 {
		callerID = parseMaxInt64(sourceMap["userId"])
	}
	if callerID == 0 {
		callerID = parseMaxInt64(sourceMap["sender"])
	}

	isVideo := false
	if v, ok := sourceMap["video"].(bool); ok && v {
		isVideo = true
	} else if t, ok := sourceMap["type"].(string); ok && (t == "VIDEO" || t == "video") {
		isVideo = true
	}

	status, _ := sourceMap["status"].(string)
	if status == "" {
		status, _ = sourceMap["event"].(string)
	}

	myViewerID := u.MaxViewerID

	// Ignore our own outgoing calls started from another client.
	if myViewerID != 0 && callerID == myViewerID {
		log.Printf("[Call Notice] Ignored outgoing call event from self (viewerID=%d)", myViewerID)
		return
	}

	targetChatID := chatID
	if targetChatID == 0 && myViewerID != 0 && callerID != 0 {
		targetChatID = myViewerID ^ callerID
	}

	var roomID id.RoomID
	if u != nil && targetChatID != 0 {
		roomID = u.GetPortalRoom(targetChatID)
	}
	if roomID == "" && chatID != 0 && u != nil {
		roomID = u.GetPortalRoom(chatID)
	}

	if AppConfig.Sync.ManualPortals && roomID == "" {
		return
	}

	callerName := ""
	if callerID != 0 {
		callerName, _ = resolveContactProfileForUser(ctx, u, callerID)
	}
	if callerName == "" && u != nil && targetChatID != 0 {
		callerName = u.GetPortalTitle(targetChatID)
	}
	if callerName == "" && callerID != 0 {
		callerName = fmt.Sprintf("Пользователь #%d", callerID)
	}
	if callerName == "" {
		callerName = "Собеседник"
	}

	callTypeStr := "аудиозвонок"
	if isVideo {
		callTypeStr = "видеозвонок"
	}

	var noticeHTML string
	isDirect := (targetChatID > 0)

	switch status {
	case "MISSED", "MISSED_CALL", "CANCEL", "CANCELLED":
		if isDirect {
			noticeHTML = fmt.Sprintf("<b>Пропущенный %s в MAX</b>", callTypeStr)
		} else {
			noticeHTML = fmt.Sprintf("<b>Пропущенный %s в MAX</b><br/>От: <b>%s</b>", callTypeStr, callerName)
		}
	default:
		if isDirect {
			noticeHTML = fmt.Sprintf("<b>Входящий %s в MAX</b><br/><i>Ответьте в официальном приложении на смартфоне или web.max.ru.</i>", callTypeStr)
		} else {
			noticeHTML = fmt.Sprintf("<b>Входящий %s в MAX</b><br/>Звонит: <b>%s</b><br/><i>Ответьте в официальном приложении на смартфоне или web.max.ru.</i>", callTypeStr, callerName)
		}
	}

	log.Printf("[Incoming Call] Caller='%s' (ID=%d), ChatID=%d, Video=%v, Status='%s', TargetRoom=%s",
		callerName, callerID, targetChatID, isVideo, status, roomID)

	if roomID != "" {
		sendEncryptedNotice(ctx, roomID, noticeHTML)
	} else {
		// Fall back to the user's control room if no portal room exists yet.
		if u != nil && u.GetControlRoom() != "" {
			sendEncryptedNotice(ctx, u.GetControlRoom(), noticeHTML)
		}
	}
}

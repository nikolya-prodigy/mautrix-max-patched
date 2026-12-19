package bridge

import (
	"context"
	"fmt"
	"log"
	"strings"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

func cleanMatrixReplyBody(body string) string {
	if strings.HasPrefix(body, "> ") || strings.HasPrefix(body, ">") {
		parts := strings.SplitN(body, "\n\n", 2)
		if len(parts) == 2 {
			return strings.TrimSpace(parts[1])
		}
	}
	return body
}

func handleOutgoingMatrixTyping(ctx context.Context, evt *event.Event, targetChatID int64) {
	evt.Content.ParseRaw(event.EphemeralEventTyping)
	var userIDs []string
	if typing, ok := evt.Content.Parsed.(*event.TypingEventContent); ok && typing != nil {
		for _, uid := range typing.UserIDs {
			userIDs = append(userIDs, string(uid))
		}
	}
	if len(userIDs) == 0 && evt.Content.Raw != nil {
		if uids, ok := evt.Content.Raw["user_ids"].([]interface{}); ok {
			for _, u := range uids {
				if uStr, ok := u.(string); ok {
					userIDs = append(userIDs, uStr)
				}
			}
		}
	}
	for _, uid := range userIDs {
		uMXID := id.UserID(uid)
		if HasPermission(uMXID, PermissionUser) {
			u := globalUserManager.GetUserByMXID(uMXID, false)
			if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
				_ = u.MaxClient.SendTypingNotification(targetChatID)
			}
			break
		}
	}
}

func handleOutgoingMatrixLocation(ctx context.Context, user *User, evt *event.Event, targetChatID int64, body string) bool {
	var isLocationMsg bool
	var locLat, locLon float64
	if msgContent, ok := evt.Content.Parsed.(*event.MessageEventContent); ok && msgContent != nil {
		if msgContent.MsgType == event.MsgLocation {
			isLocationMsg = true
			if msgContent.GeoURI != "" {
				_, _ = fmt.Sscanf(msgContent.GeoURI, "geo:%f,%f", &locLat, &locLon)
			}
		}
	}
	if !isLocationMsg && evt.Content.Raw != nil {
		msgType, _ := evt.Content.Raw["msgtype"].(string)
		if msgType == "m.location" {
			isLocationMsg = true
			if geoStr, ok := evt.Content.Raw["geo_uri"].(string); ok && geoStr != "" {
				_, _ = fmt.Sscanf(geoStr, "geo:%f,%f", &locLat, &locLon)
			} else if locMap, ok := evt.Content.Raw["org.matrix.msc3488.location"].(map[string]interface{}); ok {
				if uriStr, ok := locMap["uri"].(string); ok {
					_, _ = fmt.Sscanf(uriStr, "geo:%f,%f", &locLat, &locLon)
				}
			}
		}
	}
	if !isLocationMsg && strings.HasPrefix(body, "geo:") {
		isLocationMsg = true
		_, _ = fmt.Sscanf(body, "geo:%f,%f", &locLat, &locLon)
	}

	if !isLocationMsg || (locLat == 0 && locLon == 0) {
		return false
	}

	attaches := []map[string]interface{}{
		{
			"_type":     "LOCATION",
			"latitude":  locLat,
			"longitude": locLon,
		},
	}
	var client *maxgo.Client
	if user != nil && user.MaxClient != nil && user.MaxClient.IsConnected() {
		client = user.MaxClient
	}
	if client == nil || !client.IsConnected() {
		if user != nil && user.IsAuthed {
			user.EnqueueOutbox(OutboxItem{
				Type:        OutboxTypeLocation,
				ChatID:      targetChatID,
				Attaches:    attaches,
				MatrixEvtID: evt.ID,
				RoomID:      evt.RoomID,
			})
			sendEncryptedNotice(ctx, evt.RoomID, "Нет соединения с MAX. Геолокация добавлена в очередь отправки и будет доставлена при переподключении.")
			return true
		}
		sendEncryptedNotice(ctx, evt.RoomID, "<b>Мост не подключен к MAX.</b> Выполните <code>вход <номер></code>.")
		return true
	}

	sentCID := client.NextCID()
	registerOutgoingCID(sentCID, evt.ID)
	_, err := client.SendMessageWithAttachesCID(targetChatID, sentCID, "", attaches)
	if err == nil {
		log.Printf("[Matrix -> MAX Location SUCCESS] Relayed location to MAX ChatID=%d", targetChatID)
	} else {
		rollbackOutgoingCID(sentCID)
		log.Printf("[Matrix -> MAX Location ERROR] %v", err)
	}
	return true
}

func handleOutgoingMatrixMessage(ctx context.Context, user *User, evt *event.Event, targetChatID int64, isControlRoom bool, body string) {
	cleanBody := strings.TrimSpace(body)
	if cleanBody == "" {
		return
	}

	// In-portal service commands require a leading '!' prefix so regular messages are never intercepted.
	if strings.HasPrefix(cleanBody, "!") {
		cmdToken := strings.TrimSpace(strings.TrimPrefix(cleanBody, "!"))
		parts := strings.Fields(cmdToken)
		if len(parts) > 0 && parts[0] == "история" {
			handlePortalBackfill(ctx, user, evt, cmdToken, targetChatID)
			return
		}
		if len(parts) > 0 && parts[0] == "ссылка" {
			handlePortalInviteLink(ctx, user, evt, targetChatID)
			return
		}
		if len(parts) > 0 && (parts[0] == "онлайн" || parts[0] == "online") {
			handlePortalOnlineStatus(ctx, user, evt, targetChatID)
			return
		}
		if handleControlRoomCommands(ctx, user, evt, cmdToken) {
			return
		}
	}

	if isControlRoom {
		if handleControlRoomCommands(ctx, user, evt, cleanBody) {
			return
		}
	}

	user.mu.RLock()
	isAuthed := user.IsAuthed
	user.mu.RUnlock()
	if !isAuthed {
		if evt.ID != "" && evt.RoomID != "" && as != nil {
			_, _ = as.BotIntent().RedactEvent(ctx, evt.RoomID, evt.ID, mautrix.ReqRedact{
				Reason: "Пользователь не авторизован в MAX",
			})
		}
		ctrlRoom := user.EnsureControlRoom(ctx)
		if ctrlRoom != "" {
			sendEncryptedNotice(ctx, ctrlRoom, "<b>Сообщение не отправлено в MAX</b><br/><br/>Вы попытались отправить сообщение в чат MAX, но ваш аккаунт Matrix не подключен к MAX.<br/><br/>Чтобы отправлять сообщения, введите в этом диалоге команду:<br/><code>вход +7XXXXXXXXXX</code> со своим номером телефона.")
		}
		return
	}

	var isMatrixEdit bool
	var targetMatrixEventID id.EventID
	if msgContent, ok := evt.Content.Parsed.(*event.MessageEventContent); ok && msgContent != nil {
		if msgContent.RelatesTo != nil && msgContent.RelatesTo.Type == event.RelReplace {
			isMatrixEdit = true
			targetMatrixEventID = msgContent.RelatesTo.EventID
		}
	}
	if !isMatrixEdit && evt.Content.Raw != nil {
		if relatesTo, ok := evt.Content.Raw["m.relates_to"].(map[string]interface{}); ok {
			if relType, ok := relatesTo["rel_type"].(string); ok && relType == "m.replace" {
				isMatrixEdit = true
				if tEvtID, ok := relatesTo["event_id"].(string); ok {
					targetMatrixEventID = id.EventID(tEvtID)
				}
			}
		}
	}

	var isMatrixReply bool
	var replyTargetEventID id.EventID
	if msgContent, ok := evt.Content.Parsed.(*event.MessageEventContent); ok && msgContent != nil {
		if msgContent.RelatesTo != nil && msgContent.RelatesTo.InReplyTo != nil && msgContent.RelatesTo.InReplyTo.EventID != "" {
			isMatrixReply = true
			replyTargetEventID = msgContent.RelatesTo.InReplyTo.EventID
		}
	}
	if !isMatrixReply && evt.Content.Raw != nil {
		if relatesTo, ok := evt.Content.Raw["m.relates_to"].(map[string]interface{}); ok {
			if inReplyTo, ok := relatesTo["m.in_reply_to"].(map[string]interface{}); ok {
				if tEvtID, ok := inReplyTo["event_id"].(string); ok && tEvtID != "" {
					isMatrixReply = true
					replyTargetEventID = id.EventID(tEvtID)
				}
			}
		}
	}

	var client *maxgo.Client
	if user != nil && user.MaxClient != nil && user.MaxClient.IsConnected() {
		client = user.MaxClient
	}
	if client == nil || !client.IsConnected() {
		if user != nil && user.IsAuthed {
			var item OutboxItem
			if isMatrixEdit && targetMatrixEventID != "" {
				maxMsgID := getMaxMsgIDForEventID(targetMatrixEventID)
				item = OutboxItem{
					Type:        OutboxTypeEdit,
					ChatID:      targetChatID,
					Text:        body,
					MaxMsgID:    maxMsgID,
					MatrixEvtID: evt.ID,
					RoomID:      evt.RoomID,
				}
			} else if isMatrixReply && replyTargetEventID != "" {
				maxMsgID := getMaxMsgIDForEventID(replyTargetEventID)
				cleanReplyBody := cleanMatrixReplyBody(body)
				item = OutboxItem{
					Type:        OutboxTypeReply,
					ChatID:      targetChatID,
					Text:        cleanReplyBody,
					ReplyToID:   maxMsgID,
					MatrixEvtID: evt.ID,
					RoomID:      evt.RoomID,
				}
			} else {
				item = OutboxItem{
					Type:        OutboxTypeText,
					ChatID:      targetChatID,
					Text:        body,
					MatrixEvtID: evt.ID,
					RoomID:      evt.RoomID,
				}
			}
			user.EnqueueOutbox(item)
			sendEncryptedNotice(ctx, evt.RoomID, "Нет соединения с MAX. Сообщение добавлено в очередь отправки и будет доставлено при переподключении.")
			return
		}
		sendEncryptedNotice(ctx, evt.RoomID, "<b>Мост не подключен к MAX.</b> Выполните <code>вход <номер></code>.")
		return
	}

	sentCID := client.NextCID()
	registerOutgoingCID(sentCID, evt.ID)
	var err error

	if isMatrixEdit && targetMatrixEventID != "" {
		maxMsgID := getMaxMsgIDForEventID(targetMatrixEventID)
		if maxMsgID != 0 {
			log.Printf("[Matrix -> MAX Edit] Editing MAX MsgID=%d for EventID=%s", maxMsgID, targetMatrixEventID)
			_, err = client.EditMessageCID(targetChatID, sentCID, maxMsgID, body)
		} else {
			log.Printf("[Matrix -> MAX Relay] Message to ChatID=%d (edit fallback)", targetChatID)
			_, err = client.SendMessageCID(targetChatID, sentCID, body)
		}
	} else if isMatrixReply && replyTargetEventID != "" {
		maxMsgID := getMaxMsgIDForEventID(replyTargetEventID)
		cleanReplyBody := cleanMatrixReplyBody(body)
		if maxMsgID != 0 {
			log.Printf("[Matrix -> MAX Reply] Replying to MAX MsgID=%d (EventID=%s)", maxMsgID, replyTargetEventID)
			_, err = client.SendMessageWithReplyCID(targetChatID, sentCID, cleanReplyBody, maxMsgID)
		} else {
			log.Printf("[Matrix -> MAX Relay] Message to ChatID=%d (reply fallback)", targetChatID)
			_, err = client.SendMessageCID(targetChatID, sentCID, cleanReplyBody)
		}
	} else {
		debugLog("[Matrix -> MAX Relay] Message to ChatID=%d", targetChatID)
		_, err = client.SendMessageCID(targetChatID, sentCID, body)
	}
	if err != nil {
		rollbackOutgoingCID(sentCID)
		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка отправки в MAX: %v", err))
	}
}

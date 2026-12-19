package bridge

import (
	"context"
	"fmt"
	"html"
	"log"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

// handlePortalBackfill handles the in-portal history backfill command.
func handlePortalBackfill(ctx context.Context, user *User, evt *event.Event, body string, targetChatID int64) {
	if !HasPermission(evt.Sender, PermissionUser) {
		log.Printf("[Permissions] Ignored unauthorized backfill attempt from %s", evt.Sender)
		return
	}

	if user == nil && globalUserManager != nil {
		user = globalUserManager.GetUserByMXID(evt.Sender, false)
	}

	var client *maxgo.Client
	if user != nil && user.MaxClient != nil && user.MaxClient.IsConnected() {
		client = user.MaxClient
	}
	if client == nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: ваш клиент MAX не подключен к сети. Выполните вход: <code>вход <номер></code>.")
		return
	}
	if err := client.EnsureConnected(); err != nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка: нет подключения к MAX (%v).", err))
		return
	}

	parts := strings.Fields(body)
	count := AppConfig.Sync.InitialHistoryCount
	if count <= 0 {
		count = 10
	}

	for _, p := range parts[1:] {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			count = parsed
			break
		}
	}

	sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Запрос последних %d сообщений комнаты от текущего момента...", count))

	rawReqCID := targetChatID
	if isSavedMessagesChatIDForUser(user, targetChatID) || targetChatID == 0 {
		if savedID := getSavedMessagesChatIDForUser(user); savedID != 0 {
			rawReqCID = savedID
		}
	}
	if user != nil {
		go func(targetUser *User, reqCID int64, cnt int, rRoom id.RoomID) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if err := targetUser.RequestChatHistory(bgCtx, reqCID, 0, 0, cnt, rRoom); err != nil {
				sendEncryptedNotice(bgCtx, rRoom, fmt.Sprintf("Ошибка при запросе истории: %v", err))
			}
		}(user, rawReqCID, count, evt.RoomID)
	} else if err := client.GetMessagesEx(rawReqCID, 0, 0, count); err != nil {
		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка при запросе истории: %v", err))
	}
}

// handlePortalInviteLink handles the in-portal invite link command.
func handlePortalInviteLink(ctx context.Context, user *User, evt *event.Event, targetChatID int64) {
	if !HasPermission(evt.Sender, PermissionUser) {
		log.Printf("[Permissions] Ignored unauthorized invite link attempt from %s", evt.Sender)
		return
	}

	if user == nil && globalUserManager != nil {
		user = globalUserManager.GetUserByMXID(evt.Sender, false)
	}

	if targetChatID >= 0 {
		sendEncryptedNotice(ctx, evt.RoomID, "В личных диалогах MAX ссылки-приглашения отсутствуют. Ссылки доступны только для групповых чатов и каналов.")
		return
	}

	var title string
	if user != nil {
		title = user.GetPortalTitle(targetChatID)
	}
	if title == "" {
		title = getContactTitle(targetChatID)
	}
	if title == "" {
		title = fmt.Sprintf("Группа %d", -targetChatID)
	}

	var link string
	if user != nil {
		link = user.GetPortalLink(targetChatID)
	}

	if link == "" {
		var client *maxgo.Client
		if user != nil && user.MaxClient != nil && user.MaxClient.IsConnected() {
			client = user.MaxClient
		}
		if client == nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: ваш клиент MAX не подключен к сети. Выполните вход: <code>вход <номер></code>.")
			return
		}
		if err := client.EnsureConnected(); err != nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка: нет подключения к MAX (%v).", err))
			return
		}

		l, err := client.GetChatInviteLink(ctx, targetChatID)
		if err != nil || l == "" {
			log.Printf("[InviteLink Error] ChatID=%d: %v", targetChatID, err)
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Не удалось получить ссылку-приглашение для чата <b>«%s»</b>. Убедитесь, что у вас есть права на просмотр ссылки в MAX.", html.EscapeString(title)))
			return
		}
		link = l
		if user != nil {
			user.SetPortalLink(targetChatID, link)
		}
	}

	sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ссылка-приглашение в чат <b>«%s»</b>:<br/><code>%s</code>", html.EscapeString(title), html.EscapeString(link)))
}

// handleJoinChatLink resolves and joins a MAX chat or channel by invite link (Opcodes 89 / 57).
func handleJoinChatLink(ctx context.Context, user *User, roomID id.RoomID, linkArg string) {
	linkArg = strings.TrimSpace(linkArg)
	if linkArg == "" {
		sendEncryptedNotice(ctx, roomID, "Укажите ссылку-приглашение MAX: <code>присоединиться https://max.ru/join/...</code>")
		return
	}

	var cleanLink string
	for _, word := range strings.Fields(linkArg) {
		if strings.Contains(word, "max.ru/join/") || strings.HasPrefix(word, "join/") || (len(word) > 20 && !strings.HasPrefix(word, "+")) {
			cleanLink = word
			break
		}
	}
	if cleanLink == "" {
		cleanLink = linkArg
	}

	var client *maxgo.Client
	if user != nil && user.MaxClient != nil && user.MaxClient.IsConnected() {
		client = user.MaxClient
	}
	if client == nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, roomID, "Ошибка: ваш клиент MAX не подключен к сети. Выполните вход: <code>вход <номер></code>.")
		return
	}
	if err := client.EnsureConnected(); err != nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, roomID, fmt.Sprintf("Ошибка: нет подключения к MAX (%v).", err))
		return
	}

	sendEncryptedNotice(ctx, roomID, "Присоединение к чату MAX по ссылке...")

	res, err := client.JoinChatByLink(ctx, cleanLink)
	if err != nil {
		log.Printf("[JoinChatByLink Error] Link=%s: %v", cleanLink, err)
		sendEncryptedNotice(ctx, roomID, fmt.Sprintf("Ошибка присоединения к чату: %v", err))
		return
	}

	chatMap, ok := res["chat"].(map[string]interface{})
	if !ok || chatMap == nil {
		sendEncryptedNotice(ctx, roomID, "Ошибка: сервер MAX не вернул данные чата.")
		return
	}

	var cid int64
	if idVal := parseMaxInt64(chatMap["id"]); idVal != 0 {
		cid = idVal
	} else if cidVal := parseMaxInt64(chatMap["cid"]); cidVal != 0 {
		cid = cidVal
	}

	if cid == 0 {
		sendEncryptedNotice(ctx, roomID, "Ошибка: не удалось определить ID чата.")
		return
	}

	var title string
	if t, ok := chatMap["title"].(string); ok && t != "" {
		title = t
	} else if t, ok := chatMap["name"].(string); ok && t != "" {
		title = t
	}
	if title == "" {
		title = fmt.Sprintf("MAX Chat %d", cid)
	}

	var chatType string
	if t, ok := chatMap["type"].(string); ok && t != "" {
		chatType = t
	} else {
		chatType = "GROUP"
	}
	if (chatType == "GROUP" || chatType == "CHAT" || chatType == "CHANNEL" || chatType == "BROADCAST") && cid > 0 {
		cid = -cid
	}

	var baseIconUrl string
	for _, key := range []string{"baseIconUrl", "baseRawIconUrl", "iconUrl"} {
		if u, ok := chatMap[key].(string); ok && u != "" {
			baseIconUrl = u
			break
		}
	}

	var description string
	if d, ok := chatMap["description"].(string); ok && d != "" {
		description = d
	}

	canWrite := false
	if isOwner, ok := chatMap["isViewerOwner"].(bool); ok && isOwner {
		canWrite = true
	} else if cw, ok := chatMap["viewerCanWrite"].(bool); ok && cw {
		canWrite = true
	} else if chatType != "CHANNEL" && chatType != "BROADCAST" {
		canWrite = true
	}

	if user != nil {
		user.mu.Lock()
		user.PortalTitles[cid] = title
		if baseIconUrl != "" {
			user.PortalAvatars[cid] = baseIconUrl
		}
		if description != "" {
			user.PortalTopics[cid] = description
		}
		user.PortalChatTypes[cid] = chatType
		user.PortalCanWrite[cid] = canWrite
		user.mu.Unlock()
		user.SavePortal(cid)
	}

	portalRoom := openPortalRoom(ctx, as, user, cid, title, chatType, description)
	if portalRoom != "" {
		var targetMXID id.UserID
		if user != nil {
			targetMXID = user.MXID
		}
		if targetMXID != "" {
			_, _ = as.BotIntent().InviteUser(ctx, portalRoom, &mautrix.ReqInviteUser{UserID: targetMXID})
		}
		if AppConfig.Bridge.AvatarBadge {
			go SetBadgedRoomAvatar(ctx, as, cid, baseIconUrl, title, portalRoom)
		} else if baseIconUrl != "" {
			setRoomTitleAvatarAndTopic(ctx, portalRoom, title, baseIconUrl, description)
		}
		var spaceID id.RoomID
		if user != nil {
			spaceID = user.GetSpaceRoom()
		}
		if spaceID != "" {
			ensureSpaceChild(ctx, spaceID, portalRoom, true)
		}

		if cid < 0 {
			_ = getChannelGhostIntent(ctx, cid, title, "")
		}

		syncChatPinnedMessage(ctx, user, cid, portalRoom, chatMap)

		// Silently backfill initial history for the newly joined room.
		historyCount := AppConfig.Sync.InitialHistoryCount
		if historyCount <= 0 {
			historyCount = 10
		}
		if user != nil {
			go func(targetUser *User, reqCID int64, cnt int) {
				bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				_ = targetUser.RequestChatHistory(bgCtx, reqCID, 0, 0, cnt, "")
			}(user, cid, historyCount)
		}

		sendEncryptedNotice(ctx, roomID, fmt.Sprintf("Канал подключен: <b>«%s»</b> (<a href=\"https://matrix.to/#/%s\">перейти</a>)", title, portalRoom))
	} else {
		sendEncryptedNotice(ctx, roomID, fmt.Sprintf("Вы присоединились к чату <b>«%s»</b> в MAX, но возникла ошибка при создании комнаты.", title))
	}
}

// handleOpcodeChatDeleteOrLeave handles MAX chat deletion or group leave pushes (Opcodes 52 / 58).
func handleOpcodeChatDeleteOrLeave(ctx context.Context, u *User, pkt *maxgo.Packet) {
	if pkt == nil {
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}
	var chatID int64
	if cid := parseMaxInt64(payloadMap["chatId"]); cid != 0 {
		chatID = cid
	} else if cid := parseMaxInt64(payloadMap["id"]); cid != 0 {
		chatID = cid
	}
	if chatID == 0 {
		return
	}
	log.Printf("[MAX Chat Delete/Leave Push] Received Opcode %d for ChatID=%d", pkt.Opcode, chatID)

	if u != nil {
		rID := u.GetPortalRoom(chatID)
		if rID == "" && !AppConfig.Sync.ManualPortals {
			rID = u.GetPortalRoom(-chatID)
		}

		u.DeletePortal(chatID)

		if rID != "" {
			log.Printf("[MAX Chat Delete/Leave Push] Purging room %s for ChatID=%d", rID, chatID)
			go cleanSinglePortalRoom(context.Background(), rID, chatID, true)
		}
	}
}

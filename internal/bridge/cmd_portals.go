package bridge

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func handlePortalCommands(c *commandContext) bool {
	ctx, u, client, evt, cmdClean := c.ctx, c.u, c.client, c.evt, c.cmdClean
	switch {
	case cmdClean == "лимит" || strings.HasPrefix(cmdClean, "лимит "):
		sendEncryptedNotice(ctx, evt.RoomID, u.groupLimitCommand(ctx, evt.RoomID, cmdClean))
		return true
	case cmdClean == "да" || cmdClean == "yes" || cmdClean == "создать":
		pending := getUserPendingSearch(u)
		clearUserPendingSearch(u)

		if pending == nil || time.Since(pending.CreatedAt) > 10*time.Minute {
			sendEncryptedNotice(ctx, evt.RoomID, "Нет активного запроса на создание комнаты. Сначала найдите пользователя: <code>поиск +79991234567</code>")
			return true
		}

		if client == nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: клиент MAX не подключен к серверу.")
			return true
		}

		viewerID := int64(0)
		if u != nil && u.MaxViewerID != 0 {
			viewerID = u.MaxViewerID
		}
		if viewerID == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: не удалось определить ID вашей сессии MAX.")
			return true
		}

		// Compute 1-on-1 DialogID via MAX XOR formula: DialogID = ViewerID ^ ContactID.
		dialogID := viewerID ^ pending.ContactID

		chatToUserID.Store(dialogID, pending.ContactID)
		if u != nil {
			u.ChatToUserID.Store(dialogID, pending.ContactID)
			u.mu.Lock()
			u.PortalTitles[dialogID] = pending.ContactName
			u.PortalAvatars[dialogID] = pending.AvatarURL
			u.mu.Unlock()
			u.SavePortal(dialogID)
		}

		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Создаю комнату для <b>%s</b>...", pending.ContactName))
		go func(p *PendingSearchResult, dID int64, targetUser *User) {
			pRoomID := openPortalRoom(context.Background(), as, targetUser, dID, p.ContactName, "DIALOG", "")
			if pRoomID != "" {
				if AppConfig.Bridge.AvatarBadge {
					go SetBadgedRoomAvatar(context.Background(), as, dID, p.AvatarURL, p.ContactName, pRoomID)
				}
				var targetMXID id.UserID
				if targetUser != nil {
					targetMXID = targetUser.MXID
				}
				if targetMXID != "" {
					_, _ = as.BotIntent().InviteUser(context.Background(), pRoomID, &mautrix.ReqInviteUser{
						UserID: targetMXID,
					})
				}
				if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
					_ = targetUser.MaxClient.FocusChat(dID)
				}
				sendEncryptedNotice(context.Background(), evt.RoomID, fmt.Sprintf("Комната для пользователя <b>«%s»</b> создана (<a href=\"https://matrix.to/#/%s\">перейти</a>).", p.ContactName, pRoomID))
			} else {
				sendEncryptedNotice(context.Background(), evt.RoomID, fmt.Sprintf("Ошибка создания комнаты для пользователя '%s'.", p.ContactName))
			}
		}(pending, dialogID, u)
		return true

	case strings.HasPrefix(cmdClean, "диалог ") || strings.HasPrefix(cmdClean, "чат "):
		var arg string
		if strings.HasPrefix(cmdClean, "диалог ") {
			arg = strings.TrimSpace(strings.TrimPrefix(cmdClean, "диалог"))
		} else {
			arg = strings.TrimSpace(strings.TrimPrefix(cmdClean, "чат"))
		}
		handleDialogCommand(ctx, u, evt.RoomID, arg)
		return true

	case strings.HasPrefix(cmdClean, "вступить "):
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "вступить"))
		handleSubscribeCommand(ctx, u, evt.RoomID, arg)
		return true

	case strings.HasPrefix(cmdClean, "создать-группу "):
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "создать-группу"))
		handleCreateGroupCommand(ctx, u, evt.RoomID, arg)
		return true

	case strings.HasPrefix(cmdClean, "создать-канал "):
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "создать-канал"))
		handleCreateChannelCommand(ctx, u, evt.RoomID, arg)
		return true

	case strings.HasPrefix(cmdClean, "скрыть ") || cmdClean == "скрыть":
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "скрыть"))
		if arg == "" {
			cID := GetChatIDForRoom(evt.RoomID)
			if cID != 0 {
				if u != nil {
					u.mu.Lock()
					u.PortalIgnored[cID] = true
					u.mu.Unlock()
					u.SavePortal(cID)
				}
				title := getContactTitleForUser(u, cID)
				cleanSinglePortalRoom(ctx, evt.RoomID, cID, true)
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Комната <b>«%s»</b> скрыта из Matrix (переписка в MAX сохранена).", title))
				return true
			}
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название комнаты: <code>скрыть 1</code> или <code>скрыть работа</code>")
			return true
		}
		targets := parseChatTargets(u, arg)
		if len(targets) == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Комната %q не найдена.", arg))
			return true
		}
		for _, cID := range targets {
			var rID id.RoomID
			if u != nil {
				u.mu.Lock()
				u.PortalIgnored[cID] = true
				rID = u.PortalRooms[cID]
				u.mu.Unlock()
				u.SavePortal(cID)
			}
			title := getContactTitleForUser(u, cID)
			if rID != "" {
				cleanSinglePortalRoom(ctx, rID, cID, true)
			}
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Комната <b>«%s»</b> скрыта из Matrix (переписка в MAX сохранена).", title))
		}
		return true

	case strings.HasPrefix(cmdClean, "выйти ") || cmdClean == "выйти":
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "выйти"))
		if arg == "" {
			cID := GetChatIDForRoom(evt.RoomID)
			if cID != 0 {
				if cID > 0 {
					sendEncryptedNotice(ctx, evt.RoomID, "Нельзя выйти из личного диалога.<br/>• Чтобы скрыть комнату в Matrix (сохранив переписку в MAX), используйте: <code>скрыть</code>.<br/>• Чтобы удалить диалог и всю переписку в самом MAX, используйте: <code>удалить</code>.")
					return true
				}
				title := getContactTitleForUser(u, cID)
				go func(rID id.RoomID, targetCID int64) {
					if client != nil && client.IsConnected() {
						_ = client.LeaveChat(context.Background(), targetCID)
					}
					cleanSinglePortalRoom(context.Background(), rID, targetCID, true)
				}(evt.RoomID, cID)
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Выход из группы <b>«%s»</b> в MAX выполнен. Комната удаляется...", title))
				return true
			}
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название группы/канала: <code>выйти 1</code> или <code>выйти 6В</code>")
			return true
		}
		targets := parseChatTargets(u, arg)
		if len(targets) == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Комната %q не найдена.", arg))
			return true
		}
		for _, cID := range targets {
			title := getContactTitleForUser(u, cID)
			if cID > 0 {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Нельзя выйти из личного диалога <b>«%s»</b>.<br/>• Чтобы скрыть комнату в Matrix (сохранив переписку в MAX), используйте: <code>скрыть %s</code>.<br/>• Чтобы удалить диалог и переписку в самом MAX, используйте: <code>удалить %s</code>.", title, arg, arg))
				continue
			}
			var rID id.RoomID
			if u != nil {
				rID = u.GetPortalRoom(cID)
			}

			go func(targetCID int64, roomID id.RoomID) {
				if client != nil && client.IsConnected() {
					_ = client.LeaveChat(context.Background(), targetCID)
				}
				if roomID != "" {
					cleanSinglePortalRoom(context.Background(), roomID, targetCID, true)
				}
				if u != nil {
					u.DeletePortal(targetCID)
				}
			}(cID, rID)

			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Выход из группы <b>«%s»</b> в MAX выполнен. Комната удалена.", title))
		}
		return true

	case strings.HasPrefix(cmdClean, "удалить ") || cmdClean == "удалить":
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "удалить"))
		var targetCID int64
		var rID id.RoomID
		var title string

		if arg == "" {
			targetCID = GetChatIDForRoom(evt.RoomID)
			if targetCID != 0 {
				rID = evt.RoomID
				title = getContactTitle(targetCID)
			} else {
				sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название чата: <code>удалить 1</code> или <code>удалить работа</code>")
				return true
			}
		} else {
			targets := parseChatTargets(u, arg)
			if len(targets) == 0 {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Комната %q не найдена.", arg))
				return true
			}
			if len(targets) > 1 {
				sendEncryptedNotice(ctx, evt.RoomID, "Удаление нескольких чатов одновременно не поддерживается в целях безопасности. Укажите один конкретный чат.")
				return true
			}
			targetCID = targets[0]
			if u != nil {
				rID = u.GetPortalRoom(targetCID)
			}
			title = getContactTitle(targetCID)
		}

		if u != nil {
			u.mu.Lock()
			u.PendingDeletion = &PendingChatDeletion{
				ChatID:    targetCID,
				RoomID:    rID,
				Title:     title,
				ExpiresAt: time.Now().Add(60 * time.Second),
			}
			u.mu.Unlock()
		}

		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("<b>Внимание!</b> Вы собираетесь навсегда удалить чат <b>«%s»</b> и всю историю переписки в мессенджере MAX.<br/><br/>Для подтверждения отправьте команду:<br/><code>подтвердить-удаление</code> (или <code>!подтвердить-удаление</code>)<br/>Запрос действителен 60 секунд.<br/><br/><i>Если вы хотели просто убрать комнату из Matrix без удаления переписки в MAX, используйте команду: <code>скрыть %s</code></i>", title, arg))
		return true

	case cmdClean == "подтвердить-удаление" || strings.EqualFold(cmdClean, "подтвердить удаление"):
		if u == nil {
			return true
		}
		u.mu.Lock()
		pDel := u.PendingDeletion
		u.PendingDeletion = nil
		u.mu.Unlock()

		if pDel == nil || time.Now().After(pDel.ExpiresAt) {
			sendEncryptedNotice(ctx, evt.RoomID, "Нет активного запроса на удаление чата или время ожидания истекло.<br/>Чтобы начать удаление, введите: <code>удалить &lt;номер&gt;</code>.")
			return true
		}

		go func(del *PendingChatDeletion) {
			if client != nil && client.IsConnected() {
				if del.ChatID < 0 {
					_ = client.LeaveChat(context.Background(), del.ChatID)
				} else {
					_ = client.DeleteChat(context.Background(), del.ChatID)
				}
			}
			if del.RoomID != "" {
				cleanSinglePortalRoom(context.Background(), del.RoomID, del.ChatID, true)
			}
			u.DeletePortal(del.ChatID)
		}(pDel)

		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат <b>«%s»</b> и вся переписка в MAX успешно удалены.", pDel.Title))
		return true

	case strings.EqualFold(cmdClean, "очистить все"):
		if u == nil || u.MXID != GetAdminMXID() {
			sendEncryptedNotice(ctx, evt.RoomID, "Команда полного сброса служебной комнаты доступна только администратору.")
			return true
		}
		ctrlRoom := u.GetControlRoom()
		if evt.RoomID == ctrlRoom {
			sendEncryptedNotice(ctx, evt.RoomID, "Выполняется полный сброс комнаты управления ботом...")
			userMXID := u.MXID
			aliasMXID := id.RoomAlias(fmt.Sprintf("#%s:%s", ControlRoomAlias, as.HomeserverDomain))

			req := &mautrix.ReqCreateRoom{
				Name:       BotDisplayName,
				Topic:      "Управление подключением к MAX",
				Visibility: "private",
				InitialState: func() []*event.Event {
					list := initialEncryptionState()
					if av := GetBotAvatarMXC(); av != "" {
						list = append(list, &event.Event{
							Type:     event.StateRoomAvatar,
							StateKey: ptr(""),
							Content:  event.Content{Parsed: &event.RoomAvatarEventContent{URL: id.ContentURIString(av)}},
						})
					}
					return list
				}(),
			}
			newRoom, errCreate := as.BotIntent().CreateRoom(ctx, req)
			if errCreate != nil || newRoom == nil || newRoom.RoomID == "" {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка создания новой комнаты: %v", errCreate))
				return true
			}

			ensureControlAlias(ctx, aliasMXID, newRoom.RoomID)

			oldRoomID := ctrlRoom
			if u != nil {
				u.mu.Lock()
				u.ControlRoomID = newRoom.RoomID
				u.mu.Unlock()
				_ = u.SaveToDB()
			}

			_, _ = as.BotIntent().InviteUser(ctx, newRoom.RoomID, &mautrix.ReqInviteUser{UserID: userMXID})
			disableCallsInRoom(ctx, newRoom.RoomID, userMXID)
			sendEncryptedNotice(ctx, newRoom.RoomID, "Комната управления ботом сброшена. История очищена.")

			go func(oldID id.RoomID) {
				time.Sleep(1 * time.Second)
				_ = as.BotIntent().EnsureJoined(context.Background(), oldID)
				_, _ = as.BotIntent().KickUser(context.Background(), oldID, &mautrix.ReqKickUser{UserID: userMXID, Reason: "Сброс комнаты"})
				_, _ = as.BotIntent().LeaveRoom(context.Background(), oldID)
				purgeRoomFromSynapse(context.Background(), oldID)
			}(oldRoomID)

			return true
		}

		count, err := redactRoomMessages(ctx, evt.RoomID, 5000)
		if err != nil {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка очистки сообщений: %v", err))
		} else {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Очищено сообщений: %d", count))
		}
		return true

	case cmdClean == "очистить" || strings.HasPrefix(cmdClean, "очистить "):
		limit := 50
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "очистить"))
		if arg != "" {
			if parsed, err := strconv.Atoi(arg); err == nil && parsed > 0 {
				limit = parsed
			}
		}
		count, err := redactRoomMessages(ctx, evt.RoomID, limit)
		if err != nil {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка очистки сообщений: %v", err))
		} else {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Очищено сообщений: %d", count))
		}
		return true

	case strings.HasPrefix(cmdClean, "история"):
		args := splitArgsRespectingQuotes(cmdClean)
		if len(args) < 2 {
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название чата: <code>история 1 [кол-во]</code> или <code>история работа [кол-во]</code>")
			return true
		}
		targets := parseChatTargets(u, args[1])
		if len(targets) == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат %q не найден.", args[1]))
			return true
		}
		if client == nil {
			sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: клиент MAX не инициализирован.")
			return true
		}
		if err := client.EnsureConnected(); err != nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка: нет подключения к MAX (%v).", err))
			return true
		}
		count := AppConfig.Sync.InitialHistoryCount
		if count <= 0 {
			count = 10
		}
		if len(args) >= 3 {
			if parsed, err := strconv.Atoi(args[2]); err == nil && parsed > 0 {
				count = parsed
			}
		}
		for _, targetCID := range targets {
			title := getContactTitleForUser(u, targetCID)
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Запрос последних %d сообщений для <b>«%s»</b>...", count, title))
			rawReqCID := targetCID
			if isSavedMessagesChatIDForUser(u, targetCID) || targetCID == 0 {
				if savedID := getSavedMessagesChatIDForUser(u); savedID != 0 {
					rawReqCID = savedID
				}
			}
			if u != nil {
				go func(targetUser *User, reqCID int64, cnt int, rRoom id.RoomID) {
					bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
					defer cancel()
					if err := targetUser.RequestChatHistory(bgCtx, reqCID, 0, 0, cnt, rRoom); err != nil {
						sendEncryptedNotice(bgCtx, rRoom, fmt.Sprintf("Ошибка при запросе истории: %v", err))
					}
				}(u, rawReqCID, count, evt.RoomID)
			} else {
				_ = client.GetMessagesEx(rawReqCID, 0, 0, count)
			}
		}
		return true

	case strings.HasPrefix(cmdClean, "ссылка"):
		authed := u != nil && u.IsAuthed
		if !authed {
			sendEncryptedNotice(ctx, evt.RoomID, "Вы не авторизованы в MAX.<br/>Сначала выполните вход: <code>вход &lt;номер_телефона&gt;</code>")
			return true
		}
		args := splitArgsRespectingQuotes(cmdClean)
		if len(args) < 2 {
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название чата: <code>ссылка 1</code> или <code>ссылка работа</code>")
			return true
		}
		targets := parseChatTargets(u, args[1])
		if len(targets) == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат %q не найден. Введите <code>чаты</code> для просмотра доступных.", args[1]))
			return true
		}
		for _, targetCID := range targets {
			title := getContactTitleForUser(u, targetCID)
			if targetCID >= 0 {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат <b>«%s»</b> является личным диалогом. В личных диалогах MAX ссылки-приглашения отсутствуют. Ссылки доступны только для групповых чатов и каналов.", html.EscapeString(title)))
				continue
			}
			link := u.GetPortalLink(targetCID)
			if link == "" {
				var client *maxgo.Client
				if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
					client = u.MaxClient
				}
				if client != nil {
					l, err := client.GetChatInviteLink(ctx, targetCID)
					if err == nil && l != "" {
						link = l
						u.SetPortalLink(targetCID, link)
					}
				}
			}
			if link != "" {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ссылка-приглашение в чат <b>«%s»</b>:<br/><code>%s</code>", html.EscapeString(title), html.EscapeString(link)))
			} else {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Не удалось получить ссылку-приглашение для чата <b>«%s»</b>. Убедитесь, что у вас есть права на просмотр ссылки в MAX.", html.EscapeString(title)))
			}
		}
		return true

	case strings.HasPrefix(cmdClean, "онлайн"):
		authed := u != nil && u.IsAuthed
		if !authed {
			sendEncryptedNotice(ctx, evt.RoomID, "Вы не авторизованы в MAX.<br/>Сначала выполните вход: <code>вход &lt;номер_телефона&gt;</code>")
			return true
		}
		args := splitArgsRespectingQuotes(cmdClean)
		if len(args) < 2 {
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название собеседника: <code>онлайн 1</code> или <code>онлайн иван</code>")
			return true
		}
		targets := parseChatTargets(u, args[1])
		if len(targets) == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат %q не найден. Введите <code>чаты</code> для просмотра доступных.", args[1]))
			return true
		}
		var client *maxgo.Client
		if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
			client = u.MaxClient
		}
		for _, targetCID := range targets {
			if targetCID < 0 {
				title := getContactTitleForUser(u, targetCID)
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат <b>«%s»</b> является группой или каналом. Статус онлайна доступен только для личных диалогов.", html.EscapeString(title)))
				continue
			}
			cType := ""
			if u != nil {
				u.mu.RLock()
				cType = u.PortalChatTypes[targetCID]
				u.mu.RUnlock()
			}
			if cType == "BOT" || isMaxSystemBotChatIDForUser(u, targetCID) {
				title := getContactTitleForUser(u, targetCID)
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат <b>«%s»</b> является ботом или сервисным каналом. Статус онлайна для него не применим.", html.EscapeString(title)))
				continue
			}
			targetUID := int64(0)
			if u != nil {
				if val, ok := u.ChatToUserID.Load(targetCID); ok {
					if uid, ok := val.(int64); ok {
						targetUID = uid
					}
				}
				if targetUID == 0 && u.MaxViewerID != 0 {
					targetUID = u.MaxViewerID ^ targetCID
				}
			}
			if targetUID == 0 {
				if val, ok := chatToUserID.Load(targetCID); ok {
					if uid, ok := val.(int64); ok {
						targetUID = uid
					}
				}
			}
			if targetUID == 0 {
				targetUID = targetCID
			}
			if client != nil && client.IsConnected() && targetCID != 0 {
				_ = client.FocusChat(targetCID)
			}
			title := getContactTitleForUser(u, targetCID)
			msg := formatOnlineStatusMessage(targetUID, title, false)
			sendEncryptedNotice(ctx, evt.RoomID, msg)
		}
		return true

	case cmdClean == "чаты" || strings.HasPrefix(cmdClean, "чаты "):
		if u == nil || !u.resolveMissingChatTitles(ctx) {
			sendEncryptedNotice(ctx, evt.RoomID, "Вы не авторизованы в MAX.<br/>Сначала выполните вход: <code>вход &lt;номер_телефона&gt;</code>")
			return true
		}

		groups, direct, bots := getSortedChatEntries(u)

		chatList := make([]int64, 0, len(groups)+len(direct)+len(bots))

		var sb strings.Builder
		sb.WriteString("<b>Список чатов MAX:</b><br/><br/>")

		itemNum := 1
		renderSection := func(sectionTitle string, list []chatEntry) {
			if len(list) == 0 {
				return
			}
			sb.WriteString(fmt.Sprintf("<b>%s:</b><br/>", sectionTitle))
			for i, item := range list {
				chatList = append(chatList, item.id)

				displayTitle := truncateListTitle(item.title, 24)
				if item.roomID != "" {
					sb.WriteString(fmt.Sprintf("🟢 %d. <b>%s</b>", itemNum, html.EscapeString(displayTitle)))
				} else {
					sb.WriteString(fmt.Sprintf("🔴 %d. <b>%s</b>", itemNum, html.EscapeString(displayTitle)))
				}
				if i < len(list)-1 {
					sb.WriteString("<br/>")
				}
				itemNum++
			}
			sb.WriteString("<br/><br/>")
		}

		renderSection("Группы и каналы", groups)
		renderSection("Личные диалоги", direct)
		renderSection("Боты и сервисы", bots)

		u.SetChatListIndex(chatList)

		if itemNum == 1 {
			sb.WriteString("Чаты пока не сохранены в памяти моста.<br/>")
		} else {
			sb.WriteString("<b>Управление:</b><br/>")
			sb.WriteString("• <code>создать 1</code> — создать комнату<br/>")
			sb.WriteString("• <code>создать 1,3,5</code> — несколько комнат<br/>")
			sb.WriteString("• <code>создать 1-4</code> — диапазон номеров<br/>")
			sb.WriteString("• <code>создать работа</code> — по части названия<br/>")
			sb.WriteString("• <code>скрыть 1</code> — скрыть комнату из Matrix (в MAX всё остаётся)<br/>")
			sb.WriteString("• <code>выйти 1</code> — выйти из группы/канала в MAX<br/>")
			sb.WriteString("• <code>удалить 1</code> — удалить чат и переписку в MAX (с подтверждением)")
		}
		sendEncryptedNotice(ctx, evt.RoomID, sb.String())
		return true

	case strings.HasPrefix(cmdClean, "создать "):
		authed := u != nil && u.IsAuthed
		if !authed {
			sendEncryptedNotice(ctx, evt.RoomID, "Вы не авторизованы в MAX.<br/>Сначала выполните вход: <code>вход &lt;номер_телефона&gt;</code>")
			return true
		}
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "создать"))
		if arg == "" {
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер или название чата: <code>создать 1</code> или <code>создать 1, 3, 5</code> или <code>создать работа</code>")
			return true
		}

		targets := parseChatTargets(u, arg)
		if len(targets) == 0 {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат %q не найден. Введите <code>чаты</code> для просмотра доступных.", arg))
			return true
		}

		for _, cID := range targets {
			var title, avatar string
			if u != nil {
				u.mu.RLock()
				title = u.PortalTitles[cID]
				if title == "" && cID < 0 {
					title = u.PortalTitles[-cID]
				}
				avatar = u.PortalAvatars[cID]
				if avatar == "" && cID < 0 {
					avatar = u.PortalAvatars[-cID]
				}
				if avatar == "" && cID > 0 {
					if mappedUID, ok := u.ChatToUserID.Load(cID); ok {
						if uid, okUID := mappedUID.(int64); okUID && uid > 0 {
							avatar = u.PortalAvatars[uid]
						}
					}
					if avatar == "" && u.MaxViewerID != 0 {
						partnerID := u.MaxViewerID ^ cID
						if partnerID != 0 {
							avatar = u.PortalAvatars[partnerID]
						}
					}
					if avatar == "" {
						if mappedUID, ok := chatToUserID.Load(cID); ok {
							avatar = u.PortalAvatars[mappedUID.(int64)]
						}
					}
				}
				u.mu.RUnlock()
			}

			if AppConfig.Sync.IsolateContacts {
				avatar = u.privatePortalAvatar(cID)
				title = getContactTitleForUser(u, cID)
			} else if title == "" {
				title = getContactTitleForUser(u, cID)
			}
			if title == "" {
				title = fmt.Sprintf("Chat %d", cID)
			}

			cType := "DIALOG"
			if u != nil {
				u.mu.RLock()
				if pt, ok := u.PortalChatTypes[cID]; ok && pt != "" {
					cType = pt
				} else if pt, ok := u.PortalChatTypes[-cID]; ok && pt != "" {
					cType = pt
				}
				u.mu.RUnlock()
			}
			if cType == "DIALOG" {
				if cID < 0 {
					cType = "GROUP"
				} else if isMaxSystemBotChatIDForUser(u, cID) {
					cType = "BOT"
				}
			}

			if u != nil {
				u.mu.Lock()
				u.PortalIgnored[cID] = false
				u.mu.Unlock()
				u.SavePortal(cID)
			}

			portalRoom := openPortalRoom(ctx, as, u, cID, title, cType, "")
			if portalRoom != "" {
				if AppConfig.Bridge.AvatarBadge {
					go SetBadgedRoomAvatar(ctx, as, cID, avatar, title, portalRoom)
				} else if avatar != "" {
					setRoomTitleAvatarAndTopic(ctx, portalRoom, title, avatar, "")
				}
				var spaceID id.RoomID
				if u != nil {
					spaceID = u.GetSpaceRoom()
				}
				if spaceID != "" {
					ensureSpaceChild(ctx, spaceID, portalRoom, true)
				}

				if cID < 0 {
					_ = getChannelGhostIntent(ctx, cID, title, "")
				}

				// Sync pinned message before backfilling history.
				syncChatPinnedMessage(ctx, u, cID, portalRoom, nil)

				// Automatically backfill initial history when creating a room.
				historyCount := AppConfig.Sync.InitialHistoryCount
				if historyCount <= 0 {
					historyCount = 10
				}
				rawReqCID := cID
				if isSavedMessagesChatIDForUser(u, cID) || cID == 0 {
					if savedID := getSavedMessagesChatIDForUser(u); savedID != 0 {
						rawReqCID = savedID
					}
				}
				if u != nil {
					go func(targetUser *User, reqCID int64, cnt int) {
						bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
						defer cancel()
						_ = targetUser.RequestChatHistory(bgCtx, reqCID, 0, 0, cnt, "")
					}(u, rawReqCID, historyCount)
				} else {
					_ = client.GetMessagesEx(rawReqCID, 0, 0, historyCount)
				}

				targetMXID := evt.Sender
				if targetMXID != "" {
					_, _ = as.BotIntent().InviteUser(ctx, portalRoom, &mautrix.ReqInviteUser{UserID: targetMXID})
				}

				if cType == "CHANNEL" || cType == "BROADCAST" {
					sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Канал подключен: <b>«%s»</b> (<a href=\"https://matrix.to/#/%s\">перейти</a>)", title, portalRoom))
				} else {
					sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Комната для чата <b>«%s»</b> создана (<a href=\"https://matrix.to/#/%s\">перейти</a>)", title, portalRoom))
				}
			} else {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка создания комнаты <b>«%s»</b>.", title))
			}
		}
		return true

	case cmdClean == "каналы":
		handleRecommendations(ctx, u, evt.RoomID, 1)
		return true

	case strings.HasPrefix(cmdClean, "каналы "):
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "каналы"))
		if pageNum, err := strconv.Atoi(arg); err == nil && pageNum > 0 {
			handleRecommendations(ctx, u, evt.RoomID, pageNum)
			return true
		}
		sendEncryptedNotice(ctx, evt.RoomID, "Использование: <code>каналы</code> или <code>каналы &lt;страница&gt;</code> (например, <code>каналы 2</code>).<br/>Для поиска каналов используйте: <code>найти &lt;запрос&gt;</code>")
		return true

	case cmdClean == "найти":
		sendEncryptedNotice(ctx, evt.RoomID, "Укажите поисковый запрос: <code>найти &lt;текст&gt;</code> (например, <code>найти новости</code>).<br/>Для просмотра рекомендованных каналов используйте: <code>каналы</code>")
		return true

	case strings.HasPrefix(cmdClean, "найти "):
		arg := strings.TrimSpace(strings.TrimPrefix(cmdClean, "найти"))
		if arg == "" {
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите поисковый запрос: <code>найти &lt;текст&gt;</code>.<br/>Для просмотра рекомендованных каналов используйте: <code>каналы</code>")
			return true
		}
		if pageNum, err := strconv.Atoi(arg); err == nil && pageNum > 0 && pageNum <= 50 {
			if getSearchSession(u) != nil {
				handleShowPage(ctx, u, evt.RoomID, pageNum)
				return true
			}
		}
		handleGlobalSearch(ctx, u, evt.RoomID, arg)
		return true

	case strings.HasPrefix(cmdClean, "поиск "):
		phone := strings.TrimSpace(strings.TrimPrefix(cmdClean, "поиск"))
		if phone == "" {
			sendEncryptedNotice(ctx, evt.RoomID, "Укажите номер телефона: <code>поиск +79991234567</code><br/>Для поиска каналов и групп используйте: <code>найти &lt;название&gt;</code>")
			return true
		}
		if !isLikelyPhoneNumber(phone) {
			sendEncryptedNotice(ctx, evt.RoomID, "Команда <code>поиск</code> предназначена для поиска контактов по номеру телефона: <code>поиск +79991234567</code><br/>Для поиска каналов и групп используйте: <code>найти "+html.EscapeString(phone)+"</code>")
			return true
		}
		if client == nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: клиент MAX не подключен к серверу.")
			return true
		}
		if u != nil && u.MXID != "" {
			pendingSearchRoom.Store(string(u.MXID), evt.RoomID)
		}
		pendingSearchRoom.Store("search", evt.RoomID)
		err := client.SearchByPhone(phone)
		if err != nil {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Ошибка отправки запроса поиска: %v", err))
		} else {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Поиск пользователя в MAX по номеру <b>%s</b>...", phone))
		}
		return true

	}
	return false
}

func truncateListTitle(s string, maxLen int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxLen {
		return string(runes)
	}
	return string(runes[:maxLen-1]) + "…"
}

func isGroupChatType(cType string) bool {
	upper := strings.ToUpper(strings.TrimSpace(cType))
	return upper == "GROUP" || upper == "CHAT" || upper == "CHANNEL" || upper == "BROADCAST"
}

func handlePortalOnlineStatus(ctx context.Context, u *User, evt *event.Event, chatID int64) {
	if chatID == 0 {
		sendEncryptedNotice(ctx, evt.RoomID, "Команда <code>!онлайн</code> доступна только в личных диалогах.<br/>Для проверки статуса собеседника из чата бота используйте: <code>онлайн &lt;чат&gt;</code>.")
		return
	}

	if u != nil && isSavedMessagesChatIDForUser(u, chatID) {
		sendEncryptedNotice(ctx, evt.RoomID, "Это чат <b>«Избранное»</b>. Статус онлайна для него не применим.")
		return
	}

	cType := ""
	if u != nil {
		u.mu.RLock()
		cType = u.PortalChatTypes[chatID]
		u.mu.RUnlock()
	}
	if cType == "" && globalDB != nil {
		if p, err := globalDB.GetPortalByRoomID(evt.RoomID); err == nil && p != nil {
			cType = p.ChatType
		}
	}
	if isGroupChatType(cType) || chatID < 0 {
		title := ""
		if u != nil {
			title = u.GetPortalTitle(chatID)
		}
		if title == "" {
			title = "данного чата"
		}
		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат <b>«%s»</b> является группой или каналом. Статус онлайна доступен только для личных диалогов.", html.EscapeString(title)))
		return
	}
	if cType == "BOT" || isMaxSystemBotChatIDForUser(u, chatID) {
		title := ""
		if u != nil {
			title = u.GetPortalTitle(chatID)
		}
		if title == "" {
			title = "данного чата"
		}
		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Чат <b>«%s»</b> является ботом или сервисным каналом. Статус онлайна для него не применим.", html.EscapeString(title)))
		return
	}

	targetUID := int64(0)
	if u != nil {
		if val, ok := u.ChatToUserID.Load(chatID); ok {
			if uid, ok := val.(int64); ok {
				targetUID = uid
			}
		}
		if targetUID == 0 && u.MaxViewerID != 0 {
			targetUID = u.MaxViewerID ^ chatID
		}
	}
	if targetUID == 0 {
		if val, ok := chatToUserID.Load(chatID); ok {
			if uid, ok := val.(int64); ok {
				targetUID = uid
			}
		}
	}
	if targetUID == 0 {
		targetUID = chatID
	}

	var client *maxgo.Client
	if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
		client = u.MaxClient
	}
	if client != nil && client.IsConnected() {
		if chatID != 0 {
			_ = client.FocusChat(chatID)
		}
		if targetUID != 0 {
			_ = client.GetChatsWithIDs(1, []int64{targetUID})
		}
	}

	contactTitle := getContactTitle(targetUID)
	msg := formatOnlineStatusMessage(targetUID, contactTitle, true)
	sendEncryptedNotice(ctx, evt.RoomID, msg)
}

func handleDialogCommand(ctx context.Context, u *User, roomID id.RoomID, arg string) {
	argClean := strings.TrimSpace(arg)
	if argClean == "" {
		sendEncryptedNotice(ctx, roomID, "Укажите ID пользователя MAX или его Matrix ID госта.<br/>Пример: <code>диалог 688147771234</code> или <code>диалог @max_688147771234:domain</code>")
		return
	}

	var targetContactID int64
	if strings.HasPrefix(argClean, "@max_") {
		targetContactID = parseGhostTargetID(id.UserID(argClean))
	} else if strings.HasPrefix(argClean, "max_") {
		targetContactID = parseMaxInt64(strings.TrimPrefix(argClean, "max_"))
	} else {
		targetContactID = parseMaxInt64(argClean)
	}

	if targetContactID <= 0 {
		sendEncryptedNotice(ctx, roomID, "Некорректный ID пользователя. Укажите числовой ID или Matrix ID вида <code>@max_12345:domain</code>.")
		return
	}

	var viewerID int64
	if u != nil {
		u.mu.RLock()
		viewerID = u.MaxViewerID
		u.mu.RUnlock()
	}
	if viewerID == 0 {
		sendEncryptedNotice(ctx, roomID, "Ошибка: не удалось определить ID вашей сессии MAX. Авторизуйтесь через команду <code>вход &lt;+7...&gt;</code>.")
		return
	}

	if targetContactID == viewerID {
		sendEncryptedNotice(ctx, roomID, "Для доступа к сохраненным сообщениям используйте чат «Избранное».")
		return
	}

	dialogID := viewerID ^ targetContactID

	if u != nil {
		u.mu.RLock()
		existingRoomID, exists := u.PortalRooms[dialogID]
		u.mu.RUnlock()
		if exists && existingRoomID != "" {
			sendEncryptedNotice(ctx, roomID, fmt.Sprintf("Диалог с этим пользователем уже открыт (<a href=\"https://matrix.to/#/%s\">перейти</a>).", existingRoomID))
			return
		}
	}

	ghostIntent := as.Intent(getGhostMXID(targetContactID))
	// Prepare ghost profile before creating the portal room.
	prepareGhostProfile(ctx, ghostIntent, targetContactID)

	realName, avatarURL := resolveContactProfileForUser(ctx, u, targetContactID)
	if realName == "" {
		realName = fmt.Sprintf("Пользователь %d", targetContactID)
	}

	if u != nil {
		u.ChatToUserID.Store(dialogID, targetContactID)
		u.mu.Lock()
		u.PortalTitles[dialogID] = realName
		if avatarURL != "" {
			u.PortalAvatars[dialogID] = avatarURL
		}
		u.PortalChatTypes[dialogID] = "DIALOG"
		u.mu.Unlock()
		u.SavePortal(dialogID)
	}

	sendEncryptedNotice(ctx, roomID, fmt.Sprintf("Создаю диалог с пользователем <b>«%s»</b>...", realName))

	go func(targetUser *User, dID int64, cName string, avURL string, contactID int64) {
		pRoomID := openPortalRoom(context.Background(), as, targetUser, dID, cName, "DIALOG", "")
		if pRoomID != "" {
			if targetUser != nil {
				disableCallsInRoom(context.Background(), pRoomID, targetUser.MXID)
			}
			if AppConfig.Bridge.AvatarBadge && avURL != "" {
				go SetBadgedRoomAvatar(context.Background(), as, dID, avURL, cName, pRoomID)
			}
			if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
				_ = targetUser.MaxClient.FocusChat(dID)
			}
			sendEncryptedNotice(context.Background(), roomID, fmt.Sprintf("Комната для пользователя <b>«%s»</b> создана (<a href=\"https://matrix.to/#/%s\">перейти</a>).", cName, pRoomID))
		} else {
			sendEncryptedNotice(context.Background(), roomID, fmt.Sprintf("Ошибка создания комнаты для пользователя '%s'.", cName))
		}
	}(u, dialogID, realName, avatarURL, targetContactID)
}

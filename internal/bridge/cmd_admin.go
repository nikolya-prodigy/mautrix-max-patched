package bridge

import (
	"fmt"
	"html"
	"log"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func handleAdminCommands(c *commandContext) bool {
	ctx, u, evt, cmdClean := c.ctx, c.u, c.evt, c.cmdClean
	switch {
	case cmdClean == "обновить-ключи":
		if !HasPermission(evt.Sender, PermissionAdmin) {
			sendEncryptedNotice(ctx, evt.RoomID, "<b>Доступ запрещен:</b> команда доступна только администратору моста.")
			return true
		}
		AutoTrustDevices(ctx)
		if err := GenerateAndUploadCrossSigningKeys(ctx); err != nil {
			sendEncryptedNotice(ctx, evt.RoomID, "Не удалось проверить или опубликовать ключи перекрёстной подписи.")
			return true
		}
		if err := replenishBotKeys(ctx, cryptoHelper.Machine()); err != nil {
			sendEncryptedNotice(ctx, evt.RoomID, "Не удалось обновить одноразовые ключи устройства.")
			return true
		}
		sendEncryptedNotice(ctx, evt.RoomID, "<b>Ключи E2EE обновлены.</b> Все сессии синхронизированы.")
		return true

	case cmdClean == "обновить-аватары":
		if !HasPermission(evt.Sender, PermissionAdmin) {
			sendEncryptedNotice(ctx, evt.RoomID, "<b>Доступ запрещен:</b> команда доступна только администратору моста.")
			return true
		}
		badgedMXCCache.Range(func(key, value interface{}) bool {
			badgedMXCCache.Delete(key)
			return true
		})
		currentRoomAvatars.Range(func(key, value interface{}) bool {
			currentRoomAvatars.Delete(key)
			return true
		})

		var allPortals []*DBPortal
		if globalDB != nil {
			allPortals, _ = globalDB.GetAllPortals()
		}

		countRestored := 0
		for _, p := range allPortals {
			if p == nil || p.RoomID == "" {
				continue
			}
			var targetUser *User
			if globalUserManager != nil && p.ReceiverMXID != "" {
				targetUser = globalUserManager.GetUserByMXID(id.UserID(p.ReceiverMXID), false)
			}
			if targetUser == nil {
				targetUser = u
			}

			cid := p.ChatID
			rid := p.RoomID

			if isMaxSystemBotChatIDForUser(targetUser, cid) {
				if av := GetBotAvatarMXC(); av != "" {
					_, errAvatar := as.BotIntent().SendStateEvent(ctx, rid, event.StateRoomAvatar, "", map[string]interface{}{
						"url": av,
					})
					if errAvatar == nil {
						countRestored++
					}
				}
			} else if isSavedMessagesChatIDForUser(targetUser, cid) {
				removeDirectRoomMapping(id.UserID(p.ReceiverMXID), rid)
				_, _ = as.BotIntent().SendStateEvent(ctx, rid, event.StateRoomName, "", map[string]interface{}{
					"name": SavedMessagesTitle,
				})
				_, _ = as.BotIntent().SendStateEvent(ctx, rid, event.StateTopic, "", map[string]interface{}{
					"topic": "",
				})
				SetBadgedRoomAvatarForce(ctx, as, cid, "", SavedMessagesTitle, rid, true)
				countRestored++
			} else if AppConfig.Bridge.AvatarBadge {
				rawAvatarURL := p.Avatar
				if !strings.HasPrefix(rawAvatarURL, "http://") && !strings.HasPrefix(rawAvatarURL, "https://") {
					rawAvatarURL = ""
				}
				var partnerID int64
				if AppConfig.Sync.IsolateContacts {
					rawAvatarURL = targetUser.privatePortalAvatar(cid)
				} else if rawAvatarURL == "" && targetUser != nil {
					rawAvatarURL = targetUser.GetPortalAvatar(cid)
					if rawAvatarURL == "" && cid < 0 {
						rawAvatarURL = targetUser.GetPortalAvatar(-cid)
					}
					if rawAvatarURL == "" && targetUser.MaxViewerID != 0 && cid > 0 {
						partnerID = targetUser.MaxViewerID ^ cid
						rawAvatarURL = targetUser.GetPortalAvatar(partnerID)
					}
					if rawAvatarURL == "" {
						if mappedUID, ok := targetUser.ChatToUserID.Load(cid); ok {
							partnerID = mappedUID.(int64)
							rawAvatarURL = targetUser.GetPortalAvatar(partnerID)
						}
					}
				}
				if rawAvatarURL == "" && !AppConfig.Sync.IsolateContacts {
					if mappedUID, ok := chatToUserID.Load(cid); ok {
						partnerID = mappedUID.(int64)
					}
				}
				if rawAvatarURL == "" && partnerID != 0 && globalDB != nil {
					if _, av, err := globalDB.GetContact(partnerID); err == nil && av != "" {
						rawAvatarURL = av
					}
				}
				if rawAvatarURL != "" {
					if targetUser != nil {
						targetUser.mu.Lock()
						targetUser.PortalAvatars[cid] = rawAvatarURL
						if partnerID != 0 {
							targetUser.PortalAvatars[partnerID] = rawAvatarURL
						}
						targetUser.mu.Unlock()
						targetUser.SavePortal(cid)
					}
					p.Avatar = rawAvatarURL
					if globalDB != nil {
						_ = globalDB.SavePortal(p)
					}
				}
				title := p.Title
				if title == "" {
					title = getContactTitle(cid)
				}
				SetBadgedRoomAvatarForce(ctx, as, cid, rawAvatarURL, title, rid, true)
				countRestored++
			}
		}
		sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("<b>Аватарки синхронизированы.</b> Восстановлено: %d", countRestored))
		return true

	case cmdClean == "конфиг" || strings.HasPrefix(cmdClean, "конфиг ") || cmdClean == "config" || strings.HasPrefix(cmdClean, "config "):
		if !HasPermission(evt.Sender, PermissionAdmin) {
			sendEncryptedNotice(ctx, evt.RoomID, "<b>Доступ запрещен:</b> управление конфигурацией моста доступно только администратору.")
			return true
		}

		parts := strings.Fields(cmdClean)
		if len(parts) == 1 {
			configLock.RLock()
			cfg := AppConfig
			configLock.RUnlock()

			formatBool := func(b bool) string {
				if b {
					return "<b>вкл</b>"
				}
				return "<b>выкл</b>"
			}

			suffixStr := cfg.Bridge.DisplayNameSuffix
			if suffixStr == "" {
				suffixStr = "<i>(не задан)</i>"
			} else {
				suffixStr = fmt.Sprintf("<code>%s</code>", html.EscapeString(suffixStr))
			}

			htmlText := fmt.Sprintf(`<b>Текущая конфигурация моста:</b><br/><br/>
<b>Управление сообщениями и медиа:</b><br/>
• <code>сохранять_удаленные</code>: %s<br/>
• <code>бейдж_аватара</code>: %s<br/>
• <code>суффикс_имени</code>: %s<br/>
• <code>задержка_отключения</code>: <b>%s</b><br/>
• <code>макс_видео_мб</code>: <b>%d МБ</b><br/>
• <code>макс_видео_время</code>: <b>%s</b><br/><br/>
<b>Синхронизация чатов:</b><br/>
• <code>manual_portals</code> (только через YAML): %s<br/>
• <code>auto_create_dms_on_message</code> (только через YAML): %s<br/>
• <code>isolate_contacts</code> (только через YAML): %s<br/>
• <code>track_ghost_usage</code> (только через YAML): %s<br/>
• <code>lazy_ghosts</code> (фактически): %s<br/>
• <code>авто_создавать_лс</code>: %s<br/>
• <code>авто_создавать_группы</code>: %s<br/>
• <code>авто_создавать_каналы</code>: %s<br/>
• <code>лимит_синхронизации</code>: <b>%d</b><br/>
• <code>начальная_история</code>: <b>%d</b><br/><br/>
<i>Для изменения параметра:</i><br/>
<code>конфиг &lt;параметр&gt; &lt;значение&gt;</code><br/>
<i>Например:</i><br/>
• <code>конфиг сохранять_удаленные выкл</code><br/>
• <code>конфиг макс_видео_мб 100</code><br/>
• <code>конфиг задержка_отключения 45s</code><br/>
• <code>конфиг суффикс_имени [MAX]</code> (или <code>нет</code> для сброса)<br/>
• <code>конфиг перечитать</code> — перечитать config.yaml с диска`,
				formatBool(cfg.Bridge.PreserveDeletedMessages),
				formatBool(cfg.Bridge.AvatarBadge),
				suffixStr,
				cfg.Bridge.DisconnectNoticeDelay,
				cfg.Bridge.MaxVideoSizeMB,
				cfg.Bridge.MaxVideoDuration,
				formatBool(cfg.Sync.ManualPortals),
				formatBool(cfg.Sync.AutoCreateDMsOnMessage),
				formatBool(cfg.Sync.IsolateContacts),
				formatBool(cfg.Sync.TrackGhostUsage),
				formatBool(cfg.Sync.useLazyGhosts()),
				formatBool(cfg.Sync.CreateDMs),
				formatBool(cfg.Sync.CreateGroups),
				formatBool(cfg.Sync.CreateChannels),
				cfg.Sync.Limit,
				cfg.Sync.InitialHistoryCount,
			)
			sendEncryptedNotice(ctx, evt.RoomID, htmlText)
			return true
		}

		subCmd := strings.ToLower(parts[1])
		if subCmd == "перечитать" || subCmd == "reload" {
			if err := ReloadConfig(); err != nil {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("<b>Ошибка при чтении config.yaml:</b> %v", err))
			} else {
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Конфигурация успешно перечитана с диска.</b>")
			}
			return true
		}

		if len(parts) < 3 {
			sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверный формат:</b> укажите имя параметра и значение.<br/>Пример: <code>конфиг сохранять_удаленные вкл</code>")
			return true
		}

		param := subCmd
		valStr := strings.TrimSpace(strings.Join(parts[2:], " "))
		valLower := strings.ToLower(valStr)

		parseBoolVal := func(s string) (bool, bool) {
			switch s {
			case "вкл", "on", "true", "1", "да", "yes":
				return true, true
			case "выкл", "off", "false", "0", "нет", "no":
				return false, true
			default:
				return false, false
			}
		}

		var oldValStr, newValStr string

		configLock.Lock()
		switch param {
		case "сохранять_удаленные", "preserve_deleted_messages", "preserve_deleted":
			b, ok := parseBoolVal(valLower)
			if !ok {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите <code>вкл</code> или <code>выкл</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%t", AppConfig.Bridge.PreserveDeletedMessages)
			AppConfig.Bridge.PreserveDeletedMessages = b
			newValStr = fmt.Sprintf("%t", b)

		case "бейдж_аватара", "avatar_badge":
			b, ok := parseBoolVal(valLower)
			if !ok {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите <code>вкл</code> или <code>выкл</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%t", AppConfig.Bridge.AvatarBadge)
			AppConfig.Bridge.AvatarBadge = b
			newValStr = fmt.Sprintf("%t", b)

		case "суффикс_имени", "displayname_suffix", "suffix":
			oldValStr = AppConfig.Bridge.DisplayNameSuffix
			if valLower == "нет" || valLower == "none" || valLower == "off" || valLower == "-" || valLower == "empty" {
				AppConfig.Bridge.DisplayNameSuffix = ""
				newValStr = "(очищен)"
			} else {
				AppConfig.Bridge.DisplayNameSuffix = valStr
				newValStr = valStr
			}

		case "задержка_отключения", "disconnect_notice_delay", "disconnect_delay":
			dur, err := time.ParseDuration(valLower)
			if err != nil {
				if sec, numErr := strconv.Atoi(valLower); numErr == nil && sec > 0 {
					dur = time.Duration(sec) * time.Second
				} else {
					configLock.Unlock()
					sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверный формат времени:</b> укажите, например, <code>30s</code> или <code>1m</code>")
					return true
				}
			}
			if dur < 0 {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Ошибка:</b> задержка не может быть отрицательной.")
				return true
			}
			oldValStr = AppConfig.Bridge.DisconnectNoticeDelay.String()
			AppConfig.Bridge.DisconnectNoticeDelay = dur
			newValStr = dur.String()

		case "макс_видео_мб", "max_video_size_mb", "video_size":
			num, err := strconv.Atoi(valLower)
			if err != nil || num <= 0 {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите положительное число (МБ), например <code>50</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%d МБ", AppConfig.Bridge.MaxVideoSizeMB)
			AppConfig.Bridge.MaxVideoSizeMB = num
			newValStr = fmt.Sprintf("%d МБ", num)

		case "макс_видео_время", "max_video_duration", "video_duration":
			dur, err := time.ParseDuration(valLower)
			if err != nil {
				if min, numErr := strconv.Atoi(valLower); numErr == nil && min > 0 {
					dur = time.Duration(min) * time.Minute
				} else {
					configLock.Unlock()
					sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверный формат длительности:</b> укажите, например, <code>10m</code> или <code>15m</code>")
					return true
				}
			}
			if dur <= 0 {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Ошибка:</b> длительность должна быть больше 0.")
				return true
			}
			oldValStr = AppConfig.Bridge.MaxVideoDuration.String()
			AppConfig.Bridge.MaxVideoDuration = dur
			newValStr = dur.String()

		case "авто_создавать_лс", "create_dms":
			b, ok := parseBoolVal(valLower)
			if !ok {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите <code>вкл</code> или <code>выкл</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%t", AppConfig.Sync.CreateDMs)
			AppConfig.Sync.CreateDMs = b
			newValStr = fmt.Sprintf("%t", b)

		case "авто_создавать_группы", "create_groups":
			b, ok := parseBoolVal(valLower)
			if !ok {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите <code>вкл</code> или <code>выкл</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%t", AppConfig.Sync.CreateGroups)
			AppConfig.Sync.CreateGroups = b
			newValStr = fmt.Sprintf("%t", b)

		case "авто_создавать_каналы", "create_channels":
			b, ok := parseBoolVal(valLower)
			if !ok {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите <code>вкл</code> или <code>выкл</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%t", AppConfig.Sync.CreateChannels)
			AppConfig.Sync.CreateChannels = b
			newValStr = fmt.Sprintf("%t", b)

		case "лимит_синхронизации", "sync_limit", "limit":
			num, err := strconv.Atoi(valLower)
			if err != nil || num <= 0 {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите число, например <code>50</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%d", AppConfig.Sync.Limit)
			AppConfig.Sync.Limit = num
			newValStr = fmt.Sprintf("%d", num)

		case "начальная_история", "initial_history_count", "history_count":
			num, err := strconv.Atoi(valLower)
			if err != nil || num < 0 {
				configLock.Unlock()
				sendEncryptedNotice(ctx, evt.RoomID, "<b>Неверное значение:</b> укажите число (>= 0), например <code>10</code>")
				return true
			}
			oldValStr = fmt.Sprintf("%d", AppConfig.Sync.InitialHistoryCount)
			AppConfig.Sync.InitialHistoryCount = num
			newValStr = fmt.Sprintf("%d", num)

		default:
			configLock.Unlock()
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("<b>Неизвестный параметр:</b> <code>%s</code>.<br/>Введите <code>конфиг</code> для просмотра списка доступных настроек.", html.EscapeString(param)))
			return true
		}
		configLock.Unlock()

		if err := SaveConfig(""); err != nil {
			log.Printf("[Config Save Error] Failed to persist config to disk: %v", err)
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Параметр <code>%s</code> изменен в памяти (<b>%s</b> → <b>%s</b>), но произошла ошибка сохранения в файл: %v", html.EscapeString(param), html.EscapeString(oldValStr), html.EscapeString(newValStr), err))
		} else {
			sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Параметр <code>%s</code> успешно изменен: <b>%s</b> → <b>%s</b>.<br/>Настройки применены и сохранены в <code>config.yaml</code>.", html.EscapeString(param), html.EscapeString(oldValStr), html.EscapeString(newValStr)))
		}
		return true

	case cmdClean == "очистить-все" || cmdClean == "удалить-все":
		isPurge := cmdClean == "удалить-все"
		if isPurge && AppConfig.Sync.ManualPortals {
			sendEncryptedNotice(ctx, evt.RoomID, "В ручном режиме удаление через API администратора Synapse отключено. Для отключения отдельной комнаты используйте <code>скрыть &lt;номер&gt;</code>.")
			return true
		}
		var userMXID id.UserID
		if u != nil {
			userMXID = u.MXID
		}
		if userMXID == "" {
			sendEncryptedNotice(ctx, evt.RoomID, "Ошибка: пользователь не определен.")
			return true
		}
		ctrlRoom := id.RoomID("")
		if u != nil {
			ctrlRoom = u.GetControlRoom()
		}

		roomsToClean := make(map[id.RoomID]bool)

		var spaceRoom id.RoomID
		if u != nil {
			u.mu.RLock()
			for _, rid := range u.PortalRooms {
				if rid != "" {
					roomsToClean[rid] = true
				}
			}
			spaceRoom = u.SpaceRoomID
			u.mu.RUnlock()
		}

		if spaceRoom != "" && spaceRoom != ctrlRoom {
			roomsToClean[spaceRoom] = true
		}

		// Guard: never touch control rooms or personal spaces belonging to other users.
		if globalUserManager != nil {
			for _, otherU := range globalUserManager.GetAllUsers() {
				if otherU != nil && otherU.MXID != userMXID {
					if oCtrl := otherU.GetControlRoom(); oCtrl != "" {
						delete(roomsToClean, oCtrl)
					}
					if oSpace := otherU.GetSpaceRoom(); oSpace != "" {
						delete(roomsToClean, oSpace)
					}
				}
			}
		}
		delete(roomsToClean, ctrlRoom)

		log.Printf("[Clean Portals] User %s found %d rooms to clean (Purge=%v)", userMXID, len(roomsToClean), isPurge)

		for rid := range roomsToClean {
			_ = as.BotIntent().EnsureJoined(ctx, rid)
			_, errKick := as.BotIntent().KickUser(ctx, rid, &mautrix.ReqKickUser{UserID: userMXID, Reason: "Очистка портала"})
			_, errLeave := as.BotIntent().LeaveRoom(ctx, rid)
			log.Printf("[Clean Portals] Room %s -> KickUser err: %v, LeaveRoom err: %v", rid, errKick, errLeave)
			if isPurge {
				purgeRoomFromSynapse(ctx, rid)
			}
		}

		if isPurge && userMXID == GetAdminMXID() {
			purgeMediaFromSynapse(ctx)
		}

		if u != nil {
			u.ClearPortals()
		}

		if isPurge {
			log.Printf("[Clean Portals] User %s cleared and PURGED all portal rooms.", userMXID)
			sendEncryptedNotice(ctx, evt.RoomID, "Все комнаты удалены.")
		} else {
			log.Printf("[Clean Portals] User %s soft-cleared all portal rooms.", userMXID)
			sendEncryptedNotice(ctx, evt.RoomID, "Все комнаты очищены.")
		}
		return true

	case cmdClean == "помощь":
		helpHTML := `<b>Управление чатами и каналами:</b>
• <code>чаты</code> — список всех синхронизированных чатов и каналов
• <code>создать &lt;чат&gt;</code> * — создать комнату для чата из списка
• <code>каналы</code> — витрина рекомендованных каналов в MAX
• <code>каналы &lt;страница&gt;</code> — страница рекомендаций (например, <code>каналы 2</code>)
• <code>найти &lt;текст&gt;</code> — поиск публичных каналов и групп в MAX
• <code>найти &lt;страница&gt;</code> — переключить страницу результатов поиска
• <code>вступить &lt;номер | ссылка&gt;</code> — вступить в канал/группу (поддерживает 1, 3 или 1-4)
• <code>создать-группу &lt;название&gt;</code> — создать групповой чат в MAX
• <code>создать-канал &lt;название&gt;</code> — создать публичный канал в MAX
• <code>лимит &lt;номер группы&gt; [число|все|сброс]</code> — посмотреть или изменить лимит авторов
• <code>скрыть &lt;чат&gt;</code> * — убрать комнату только из Matrix (в MAX чат остаётся)
• <code>!скрыть</code> — убрать комнату прямо внутри нужного чата
• <code>выйти &lt;чат&gt;</code> * — выйти из группы или канала в MAX
• <code>!выйти</code> — выйти прямо внутри нужной группы или канала
• <code>удалить &lt;чат&gt;</code> * — удалить чат и всю историю в MAX (требует подтверждения)
• <code>!удалить</code> — запросить удаление прямо внутри нужного чата
• <code>подтвердить-удаление</code> — подтвердить удаление чата в MAX (в течение 60 сек)
• <code>очистить [кол-во]</code> — очистить историю сообщений в чате (по умолчанию 50)
• <code>очистить все</code> — полностью очистить чат (в чате бота — мгновенный сброс комнаты)
• <code>история &lt;чат&gt; [кол-во]</code> * — подгрузить историю в указанный чат
• <code>!Кнопка 2</code> — ответьте на меню бота или нажмите реакцию с цифрой
• <code>!доставка</code> — статус последней отправки или сообщения, на которое вы отвечаете
• <code>!история [кол-во]</code> — подгрузить историю прямо внутри нужного чата
• <code>ссылка &lt;чат&gt;</code> * — получить ссылку-приглашение в указанный чат
• <code>!ссылка</code> — получить ссылку-приглашение прямо внутри нужного чата

<b>Поиск и контакты:</b>
• <code>онлайн &lt;чат&gt;</code> * — статус и время визита собеседника
• <code>!онлайн</code> — статус собеседника прямо внутри личного чата
• <code>поиск &lt;+79991234567&gt;</code> — найти контакт в MAX по номеру телефона
• <code>диалог &lt;ID | @max_...&gt;</code> — открыть личный чат по ID пользователя MAX или госта
• <code>найти &lt;текст&gt;</code> — поиск публичных каналов, групп и ботов

<b>Авторизация и аккаунт:</b>
• <code>статус</code> — состояние подключения и сессии MAX
• <code>восстановить</code> — повторить вход по сохранённому номеру, если MAX отклонил сессию
• <code>вход &lt;+79991234567&gt;</code> — запросить SMS-код для входа в MAX
• <code>регистрация &lt;+79991234567&gt;</code> — зарегистрировать новый аккаунт MAX
• <code>код &lt;код&gt;</code> — подтвердить вход/регистрацию кодом из SMS/MAX
• <code>имя &lt;Имя&gt; [Фамилия]</code> — указать имя и фамилию при регистрации
• <code>пропустить</code> — пропустить шаг фото профиля при регистрации
• <code>пароль &lt;пароль&gt;</code> — ввести пароль 2FA (при запросе)
• <code>отмена</code> — отменить текущий процесс входа/регистрации
• <code>выход</code> — выйти из аккаунта MAX

<b>Безопасность и шифрование:</b>
• <code>верификация</code> — подтвердить ключи шифрования с ботом`

		if HasPermission(evt.Sender, PermissionAdmin) {
			helpHTML += `

<b>Администрирование:</b>
• <code>помощь админ</code> — список команд администратора и управление конфигурацией`
		}

		helpHTML += `

<b>* Как указывать &lt;чат&gt;:</b>
• <code>создать 1</code> — по номеру из списка
• <code>создать 1, 3, 5</code> — по нескольким номерам
• <code>создать 1-4</code> — по диапазону номеров
• <code>создать работа</code> — по названию чата (или его части)`
		sendEncryptedNotice(ctx, evt.RoomID, helpHTML+sourceNotice(sourceRevision))
		return true

	case strings.EqualFold(cmdClean, "помощь админ"):
		if !HasPermission(evt.Sender, PermissionAdmin) {
			sendEncryptedNotice(ctx, evt.RoomID, "<b>Доступ запрещен:</b> команда доступна только администратору моста.")
			return true
		}
		helpHTML := `<b>Административные команды:</b>
• <code>конфиг</code> — просмотр текущей конфигурации моста
• <code>конфиг &lt;параметр&gt; &lt;значение&gt;</code> — горячее изменение настройки
• <code>конфиг перечитать</code> — перечитать config.yaml с диска
• <code>синхронизация</code> — синхронизировать чаты и пространство
• <code>переподключить</code> — переподключить шлюз MAX
• <code>обновить-ключи</code> — обновить ключи шифрования
• <code>обновить-аватары</code> — принудительно обновить аватары
• <code>очистить-все</code> — мягкая очистка всех чатов
• <code>удалить-все</code> — полное удаление всех чатов`
		sendEncryptedNotice(ctx, evt.RoomID, helpHTML+sourceNotice(sourceRevision))
		return true

	}
	return false
}

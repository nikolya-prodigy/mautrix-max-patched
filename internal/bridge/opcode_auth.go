package bridge

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/id"
)

// handleServerError handles MAX server error packets (Cmd=3).
func handleServerError(ctx context.Context, u *User, pkt *maxgo.Packet) {
	var ctrlRoom id.RoomID
	if u != nil {
		ctrlRoom = u.GetControlRoom()
	}
	if payloadMap, ok := pkt.Payload.(map[string]interface{}); ok {
		locMsg, _ := payloadMap["localizedMessage"].(string)
		errMsg, _ := payloadMap["error"].(string)
		title, _ := payloadMap["title"].(string)

		msgStr, _ := payloadMap["message"].(string)

		if strings.Contains(errMsg, "auth.token-invalid") || strings.Contains(errMsg, "login.token") || strings.Contains(msgStr, "FAIL_LOGIN_TOKEN") {
			log.Printf("[MAX Auth Invalid] Session token was revoked or expired. Resetting session.")
			if u != nil {
				u.Logout(ctx)
				if u.MXID == GetAdminMXID() {
					_ = os.Remove(getDataFilePath("session.json"))
				}
			}
			if ctrlRoom != "" {
				sendEncryptedNotice(ctx, ctrlRoom, "Сессия MAX завершена (токен аннулирован или устарел). Пожалуйста, выполните повторный вход: <code>вход &lt;номер&gt;</code>")
			}
			return
		}

		if strings.Contains(errMsg, "proto.state") || strings.Contains(locMsg, "Недопустимое состояние сессии") {
			log.Printf("[MAX Server Error] Session state invalidated on server (%s). Triggering Reconnect...", errMsg)
			if u != nil && u.MaxClient != nil {
				go func() {
					_ = u.MaxClient.Reconnect()
				}()
			}
			return
		}

		displayErr := locMsg
		if displayErr == "" {
			displayErr = title
		}
		if displayErr == "" {
			displayErr = errMsg
		}
		log.Printf("[MAX Server Error] Opcode=%d Cmd=3 error=%q localizedMessage=%q title=%q", pkt.Opcode, errMsg, locMsg, title)
		if (pkt.Opcode == maxgo.OpcodeAuth || pkt.Opcode == maxgo.OpcodeLoginToken || pkt.Opcode == maxgo.OpcodeRequestSMS || pkt.Opcode == maxgo.OpcodeVerifySMS || strings.Contains(errMsg, "auth")) && displayErr != "" && ctrlRoom != "" {
			sendEncryptedNotice(ctx, ctrlRoom, fmt.Sprintf("Статус авторизации MAX: %s", displayErr))
		}
	}
}

// handleOpcodeSMSRequest handles the SMS code request response (Opcode 17).
func handleOpcodeSMSRequest(ctx context.Context, u *User, pkt *maxgo.Packet) {
	var ctrlRoom id.RoomID
	if u != nil {
		ctrlRoom = u.GetControlRoom()
	}
	if pkt.Cmd == 0 && ctrlRoom != "" {
		log.Printf("[MAX Auth] SMS code requested successfully!")
		sendEncryptedNotice(ctx, ctrlRoom, "SMS-код отправлен! Ожидайте SMS на ваш номер и введите: <code>код <шестизначный_код></code> (или просто 6 цифр)")
	}
}

// handleOpcodeSMSVerify handles the SMS code verification response (Opcode 18).
func handleOpcodeSMSVerify(ctx context.Context, u *User, pkt *maxgo.Packet) {
	var ctrlRoom id.RoomID
	if u != nil {
		ctrlRoom = u.GetControlRoom()
	}
	if pkt.Cmd == 0 && ctrlRoom != "" {
		log.Printf("[MAX Auth] SMS code verified successfully!")
		sendEncryptedNotice(ctx, ctrlRoom, "SMS-код подтвержден! Завершаю авторизацию...")
	}
}

// handleOpcodeAuth handles successful MAX authentication responses (Opcode 19/224).
func handleOpcodeAuth(ctx context.Context, u *User, pkt *maxgo.Packet) {
	isAuthOpcode := pkt.Opcode == maxgo.OpcodeAuth || pkt.Opcode == 224
	isLoginTokenResp := pkt.Opcode == maxgo.OpcodeLoginToken

	if !(isAuthOpcode || isLoginTokenResp) || pkt.Cmd != 1 {
		return
	}

	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}

	// Resolve the viewer before deriving DM peers from the login snapshot.
	var extractedID int64
	if profileMap, ok := payloadMap["profile"].(map[string]interface{}); ok {
		if idVal, ok := profileMap["id"].(int64); ok {
			extractedID = idVal
		} else if extVal, ok := profileMap["id"].(*maxgo.MaxExtValue); ok && extVal != nil {
			extractedID = extVal.Value
		}
	}
	if extractedID != 0 {
		if u != nil {
			u.mu.Lock()
			u.MaxViewerID = extractedID
			u.IsAuthed = true
			if u.MaxClient != nil {
				u.MaxClient.SetAuth(u.Token, extractedID)
			}
			u.mu.Unlock()
			_ = u.SaveToDB()
		}
	}

	pendingContactUIDs := processAuthPayload(ctx, as, u, payloadMap)

	// Parse initial presence map if included in the auth payload.
	if presMap, ok := payloadMap["presence"].(map[string]interface{}); ok && len(presMap) > 0 {
		for uidStr, pData := range presMap {
			uid, _ := strconv.ParseInt(uidStr, 10, 64)
			if uid == 0 || !isAnyUserDirectContact(uid) {
				continue
			}
			if pMap, ok := pData.(map[string]interface{}); ok {
				status := parseMaxInt64(pMap["status"])
				seenTs := parseMaxInt64(pMap["seen"])
				var seenTime time.Time
				if seenTs > 0 {
					if seenTs > 1e11 {
						seenTime = time.UnixMilli(seenTs)
					} else {
						seenTime = time.Unix(seenTs, 0)
					}
				}
				if status == 0 && seenTs > 0 {
					status = 2
				}
				now := time.Now()
				ghostPresenceCache.Store(uid, &presenceEntry{
					status:     status,
					seen:       seenTime,
					lastUpdate: now,
				})
				if globalDB != nil {
					_ = globalDB.SaveContactPresence(uid, status, seenTime, now)
				}
			}
		}
	}
	log.Printf("[MAX SESSION ONLINE!] Fully connected to MAX! (Opcode=%d)", pkt.Opcode)
	if u != nil {
		go u.RunPostAuthSync(context.Background(), pendingContactUIDs)
	}
}

func formatGroupParticipantsTitle(chatMap map[string]interface{}, myViewerID int64) string {
	parts, ok := chatMap["participants"].(map[string]interface{})
	if !ok || len(parts) == 0 {
		return ""
	}
	var otherNames []string
	var totalOthers int
	for partKey := range parts {
		partUID, _ := strconv.ParseInt(partKey, 10, 64)
		if partUID != 0 && (myViewerID == 0 || partUID != myViewerID) {
			totalOthers++
			name := getContactTitle(partUID)
			if name != "" && !strings.HasPrefix(name, "Чат ") {
				otherNames = append(otherNames, name)
			}
		}
	}
	if len(otherNames) == 0 {
		return ""
	}
	if len(otherNames) <= 3 {
		return strings.Join(otherNames, ", ")
	}
	return fmt.Sprintf("%s, %s и еще %d", otherNames[0], otherNames[1], totalOthers-2)
}

func processAuthPayload(ctx context.Context, as *appservice.AppService, user *User, payload map[string]interface{}) []int64 {
	if user == nil {
		log.Printf("[AuthPayload ERROR] Cannot process auth payload for nil user")
		return nil
	}
	if contacts, ok := payload["contacts"].([]interface{}); ok && AppConfig.Sync.TrackGhostUsage {
		user.mu.RLock()
		viewer := user.MaxViewerID
		user.mu.RUnlock()
		if profile, ok := payload["profile"].(map[string]interface{}); ok && parseMaxInt64(profile["id"]) > 0 {
			viewer = parseMaxInt64(profile["id"])
		}
		user.recordContactRefs(contacts, viewer)
	} else if _, login := payload["profile"]; login {
		// Do not rely on stale snapshots after tracking was disabled or
		// a fresh login did not provide contacts.
		user.invalidateContactSnapshot()
	}
	var pendingContactUIDs []int64
	// Extract contacts from payload.
	if contactsSlice, ok := payload["contacts"].([]interface{}); ok {
		log.Printf("[AuthPayload] Processing %d contacts from Opcode 19", len(contactsSlice))
		for _, item := range contactsSlice {
			contactMap, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			var uid int64
			if idVal, ok := contactMap["id"].(int64); ok {
				uid = idVal
			} else if extVal, ok := contactMap["id"].(*maxgo.MaxExtValue); ok && extVal != nil {
				uid = extVal.Value
			} else if strVal, ok := contactMap["id"].(string); ok {
				uid, _ = strconv.ParseInt(strVal, 10, 64)
			}
			if uid == 0 {
				continue
			}

			user.rememberServiceContact(uid, contactMap)
			name := extractContactDisplayName(contactMap)

			var avatarURL string
			for _, key := range []string{"baseRawUrl", "baseUrl", "baseIconUrl", "baseRawIconUrl", "avatarUrl", "iconUrl"} {
				if u, ok := contactMap[key].(string); ok && u != "" {
					avatarURL = u
					break
				}
			}

			if AppConfig.Sync.IsolateContacts {
				user.rememberPrivateContact(uid, name, avatarURL)
				continue
			}
			if name != "" {
				contactNames.Store(uid, name)
				if AppConfig.Sync.useLazyGhosts() {
					if avatarURL != "" {
						ghostAvatars.Store(uid, avatarURL)
					}
					continue
				}
				log.Printf("[Auth Contact] userID=%d", uid)
				go func(userID int64, displayName, avatar string) {
					bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					ghost := getGhostIntent(bgCtx, userID)
					if ghost != nil {
						syncGhostProfile(bgCtx, ghost, userID, displayName, avatar)
					}
				}(uid, name, avatarURL)
			}
		}
	}

	// Extract chats and groups from payload.
	if chatsSlice, ok := payload["chats"].([]interface{}); ok {
		log.Printf("[AuthPayload] Processing %d chats from Opcode 19", len(chatsSlice))
		pendingContactUIDs = make([]int64, 0)
		seenPendingUIDs := make(map[int64]bool)
		activeChatIDs := make(map[int64]bool)

		for _, item := range chatsSlice {
			chatMap, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if status, ok := chatMap["status"].(string); ok && (status == "CLOSED" || status == "DELETED" || status == "LEFT") {
				continue
			}
			var cid int64
			if idVal := parseMaxInt64(chatMap["id"]); idVal != 0 {
				cid = idVal
			}

			var rawChatType string
			if t, ok := chatMap["type"].(string); ok && t != "" {
				rawChatType = t
			}
			if AppConfig.Sync.ManualPortals && cid > 0 && isGroupChatType(rawChatType) {
				cid = -cid
			}
			if optMap, ok := chatMap["options"].(map[string]interface{}); ok && optMap["SERVICE_CHAT"] == true {
				rawChatType = "BOT"
			}
			if chatMap["hasBots"] == true {
				rawChatType = "BOT"
			}

			var rawTitle string
			if t, ok := chatMap["title"].(string); ok && t != "" {
				rawTitle = t
			} else if t, ok := chatMap["name"].(string); ok && t != "" {
				rawTitle = t
			}

			isGroupOrChannel := cid < 0 || rawChatType == "GROUP" || rawChatType == "CHAT" || rawChatType == "CHANNEL" || rawChatType == "BROADCAST" || rawTitle != ""

			title := rawTitle
			myViewerID := int64(0)
			if user != nil && user.MaxViewerID != 0 {
				myViewerID = user.MaxViewerID
			}

			participants, _ := chatMap["participants"].(map[string]interface{})
			skipMembers := AppConfig.Sync.useLazyGhosts() && (cid < 0 || isGroupChatType(rawChatType) || len(participants) > 2)
			resolveMembers := !AppConfig.Sync.ManualPortals || user.GetPortalRoom(cid) != ""
			if title == "" && isGroupOrChannel && !skipMembers {
				title = formatGroupParticipantsTitle(chatMap, myViewerID)
			}

			if !skipMembers {
				for partKey := range participants {
					partUID, _ := strconv.ParseInt(partKey, 10, 64)
					if partUID != 0 && (myViewerID == 0 || partUID != myViewerID) {
						if cid > 0 {
							chatToUserID.Store(cid, partUID)
							if user != nil {
								user.ChatToUserID.Store(cid, partUID)
							}
						}
						if !seenPendingUIDs[partUID] && resolveMembers {
							seenPendingUIDs[partUID] = true
							pendingContactUIDs = append(pendingContactUIDs, partUID)
						}
					}
				}
			}

			isSaved := !isGroupOrChannel && (cid == 0 || isSavedMessagesChatIDForUser(user, cid))

			var baseIconUrl string
			var chatType string
			var description string

			if isSaved {
				savedID := getSavedMessagesChatIDForUser(user)
				if savedID != 0 {
					cid = savedID
				}
				title = SavedMessagesTitle
				chatType = "DIALOG"
				baseIconUrl = ""
				description = ""
			} else if cid == 0 {
				continue
			}

			if !isSaved {
				for _, key := range []string{"baseIconUrl", "baseRawIconUrl", "iconUrl"} {
					if u, ok := chatMap[key].(string); ok && u != "" {
						baseIconUrl = u
						break
					}
				}

				if rawChatType != "" {
					chatType = rawChatType
				}

				if (chatType == "GROUP" || chatType == "CHANNEL" || chatType == "BROADCAST") && cid > 0 {
					cid = -cid
				}
				if cid < 0 {
					if chatType != "CHANNEL" && chatType != "BROADCAST" {
						chatType = "GROUP"
					}
				} else if chatType == "" {
					chatType = "DIALOG"
				}

				if d, ok := chatMap["description"].(string); ok && d != "" {
					description = d
				}
			}

			activeChatIDs[cid] = true
			if isGroupOrChannel && cid > 0 {
				activeChatIDs[-cid] = true
			}

			chatLink := parseMaxString(chatMap["link"])
			if chatLink == "" {
				chatLink = parseMaxString(chatMap["chatLink"])
			}
			if chatLink == "" {
				if sName := parseMaxString(chatMap["shortName"]); sName != "" {
					chatLink = "https://max.ru/" + strings.TrimPrefix(sName, "@")
				}
			}
			if user != nil && chatLink != "" {
				user.SetPortalLink(cid, chatLink)
			}

			var lastMsgID int64
			if lm, ok := chatMap["lastMessage"].(map[string]interface{}); ok {
				if idVal, ok := lm["cid"].(int64); ok {
					lastMsgID = idVal
				} else if idVal, ok := lm["id"].(int64); ok {
					lastMsgID = idVal
				} else if extVal, ok := lm["cid"].(*maxgo.MaxExtValue); ok && extVal != nil {
					lastMsgID = extVal.Value
				} else if extVal, ok := lm["id"].(*maxgo.MaxExtValue); ok && extVal != nil {
					lastMsgID = extVal.Value
				}
			}

			log.Printf("[Auth Chat] chatID=%d type=%q lastMsgID=%d", cid, chatType, lastMsgID)

			if user != nil && lastMsgID != 0 {
				user.mu.Lock()
				if oldFirst := user.PortalFirstMsgID[cid]; oldFirst == 0 || lastMsgID < oldFirst {
					user.PortalFirstMsgID[cid] = lastMsgID
				}
				if lastMsgID > user.PortalLastMsgID[cid] {
					user.PortalLastMsgID[cid] = lastMsgID
				}
				user.mu.Unlock()
			}

			if title != "" || baseIconUrl != "" || description != "" || chatType != "" {
				var targetRoomID id.RoomID
				var hasRoom bool
				if user != nil {
					user.mu.Lock()
					if title != "" && !strings.HasPrefix(title, "Пользователь ") && !strings.HasPrefix(title, "Чат ") {
						if !isSaved && !AppConfig.Sync.IsolateContacts {
							contactNames.Store(cid, title)
						}
						user.PortalTitles[cid] = title
					}
					if isSaved {
						user.PortalAvatars[cid] = ""
						user.PortalTopics[cid] = ""
					} else {
						if baseIconUrl != "" {
							user.PortalAvatars[cid] = baseIconUrl
						}
						if description != "" {
							user.PortalTopics[cid] = description
						}
					}
					if chatType != "" {
						user.PortalChatTypes[cid] = chatType
					}
					if AppConfig.Sync.ManualPortals && user.PortalTitles[cid] == "" {
						// Keep untitled dialogs selectable in the chat list.
						user.PortalTitles[cid] = title
					}
					targetRoomID, hasRoom = user.PortalRooms[cid]
					if AppConfig.Sync.ManualPortals && user.PortalIgnored[cid] {
						targetRoomID, hasRoom = "", false
					}
					user.mu.Unlock()
					user.SavePortal(cid)
				}

				if chatMap != nil {
					if pm, ok := chatMap["pinnedMessage"].(map[string]interface{}); ok && pm != nil {
						lastChatPinnedMsgMap.Store(cid, pm)
						if pID := parseMaxInt64(pm["id"]); pID != 0 {
							lastChatPinnedMsgID.Store(cid, pID)
						}
					} else if pID := parseMaxInt64(chatMap["pinnedMessageId"]); pID != 0 {
						lastChatPinnedMsgID.Store(cid, pID)
					}
				}

				if hasRoom && targetRoomID != "" {
					setRoomTitleAvatarAndTopic(ctx, targetRoomID, title, baseIconUrl, description)
					syncChatPinnedMessage(ctx, user, cid, targetRoomID, chatMap)
				} else {
					shouldCreate := false
					if chatType == "CHANNEL" || chatType == "BROADCAST" {
						shouldCreate = AppConfig.Sync.CreateChannels
					} else {
						shouldCreate = AppConfig.Sync.CreateGroups
					}
					
					if shouldCreate && !AppConfig.Sync.ManualPortals {
						log.Printf("[AuthPayload] Creating portal for group chatID=%d type=%q", cid, chatType)
						if chatType == "" {
							chatType = "CHAT"
						}
						newRoomID := getOrCreatePortalRoom(ctx, as, user, cid, title, chatType, description)
						if newRoomID != "" {
							if baseIconUrl != "" || description != "" {
								setRoomTitleAvatarAndTopic(ctx, newRoomID, title, baseIconUrl, description)
							}
							syncChatPinnedMessage(ctx, user, cid, newRoomID, chatMap)
						}
					}
				}
			}

			// Resolve peer user ID for untitled 1-on-1 dialogs.
			if title == "" && !isSaved && !skipMembers {
				var partnerID int64
				myViewerID := int64(0)
				if user != nil && user.MaxViewerID != 0 {
					myViewerID = user.MaxViewerID
				}
				if parts, ok := chatMap["participants"]; ok {
					if pMap, ok := parts.(map[string]interface{}); ok {
						for pIDStr := range pMap {
							pID, _ := strconv.ParseInt(pIDStr, 10, 64)
							if pID != 0 && pID != myViewerID {
								partnerID = pID
								break
							}
						}
					}
				}
				// Fall back to MAX XOR formula when participants are omitted.
				if partnerID == 0 && cid > 0 && myViewerID != 0 {
					partnerID = myViewerID ^ cid
				}
				if partnerID != 0 {
					chatToUserID.Store(cid, partnerID)
					if user != nil {
						user.ChatToUserID.Store(cid, partnerID)
					}
					log.Printf("[Auth ChatID→UserID] Mapped 1-on-1 dialog chatID=%d → partner userID=%d", cid, partnerID)

					contactTitle := ""
					if AppConfig.Sync.IsolateContacts {
						contactTitle = user.privateContact(partnerID).name
					} else if cName, ok := contactNames.Load(partnerID); ok && cName.(string) != "" {
						contactTitle = cName.(string)
					} else if globalDB != nil {
						if name, _, err := globalDB.GetContact(partnerID); err == nil && name != "" {
							contactTitle = name
							contactNames.Store(partnerID, contactTitle)
						}
					}

					if user != nil {
						user.mu.Lock()
						if AppConfig.Sync.IsolateContacts {
							if av := user.privateContact(partnerID).avatarURL; av != "" {
								user.PortalAvatars[cid] = av
							}
						} else if av, ok := user.PortalAvatars[partnerID]; ok && av != "" {
							user.PortalAvatars[cid] = av
						}
						if contactTitle != "" {
							user.PortalTitles[cid] = contactTitle
						} else if nm, ok := user.PortalTitles[partnerID]; !AppConfig.Sync.IsolateContacts && ok && nm != "" {
							if user.PortalTitles[cid] == "" || strings.HasPrefix(user.PortalTitles[cid], "Chat ") {
								user.PortalTitles[cid] = nm
							}
						}
						user.mu.Unlock()
						user.SavePortal(cid)
					}

					if contactTitle == "" && partnerID > 0 && !seenPendingUIDs[partnerID] && resolveMembers {
						seenPendingUIDs[partnerID] = true
						pendingContactUIDs = append(pendingContactUIDs, partnerID)
					}
					
					var hasRoom bool
					if user != nil {
						hasRoom = user.GetPortalRoom(cid) != ""
					}
					if !hasRoom && AppConfig.Sync.CreateDMs && !AppConfig.Sync.ManualPortals {
						if contactTitle != "" {
							log.Printf("[AuthPayload] Creating portal for dialog chatID=%d partnerID=%d", cid, partnerID)
							getOrCreatePortalRoom(ctx, as, user, cid, contactTitle, "DIALOG", "")
						} else {
							log.Printf("[AuthPayload] Deferring portal creation for dialog chatID=%d until partnerID=%d is resolved", cid, partnerID)
						}
					}
				}
			}

		}

		// A partial login snapshot must not revoke a manual approval.
		if user != nil && !AppConfig.Sync.ManualPortals {
			var candidatesToDelete []int64
			type roomToClean struct {
				roomID id.RoomID
				chatID int64
				title  string
			}
			var activeRoomsToClean []roomToClean

			user.mu.RLock()
			for pChatID, pRoomID := range user.PortalRooms {
				if isSavedMessagesChatIDForUser(user, pChatID) {
					continue
				}
				isActive := activeChatIDs[pChatID]
				if pChatID < 0 && !isActive {
					isActive = activeChatIDs[-pChatID] && (user.PortalChatTypes[pChatID] == "GROUP" || user.PortalChatTypes[pChatID] == "CHANNEL")
				}
				if !isActive {
					if pRoomID == "" {
						candidatesToDelete = append(candidatesToDelete, pChatID)
					} else if len(chatsSlice) < 40 {
						cType := user.PortalChatTypes[pChatID]
						if cType == "GROUP" || cType == "CHANNEL" || cType == "CHAT" || pChatID < 0 {
							title := user.PortalTitles[pChatID]
							activeRoomsToClean = append(activeRoomsToClean, roomToClean{
								roomID: pRoomID,
								chatID: pChatID,
								title:  title,
							})
						}
					}
				}
			}
			user.mu.RUnlock()

			for _, pChatID := range candidatesToDelete {
				user.DeletePortal(pChatID)
				log.Printf("[Auto-Prune Stale Portal %s] Removed deleted chat candidate %d from user", user.MXID, pChatID)
			}

			for _, item := range activeRoomsToClean {
				log.Printf("[Auto-Clean Left Portal %s] Group/Channel %q (ChatID=%d) is no longer active in MAX. Purging room %s...",
					user.MXID, item.title, item.chatID, item.roomID)
				user.DeletePortal(item.chatID)
				go cleanSinglePortalRoom(context.Background(), item.roomID, item.chatID, true)
			}
		}
	}

	var replyRoom id.RoomID
	if user != nil {
		user.mu.Lock()
		replyRoom = user.ListChatsReplyRoom
		user.ListChatsReplyRoom = ""
		user.mu.Unlock()
	}

	if replyRoom != "" {
		var sb strings.Builder
		sb.WriteString("<b>Список последних чатов из MAX:</b>\n\n")
		if user != nil {
			user.mu.RLock()
			for cid, title := range user.PortalTitles {
				roomID := user.PortalRooms[cid]
				roomLink := ""
				if roomID != "" {
					roomLink = fmt.Sprintf(" (<a href=\"https://matrix.to/#/%s\">Портал создан</a>)", roomID)
				}
				sb.WriteString(fmt.Sprintf("• `chatID: %d` — <b>%s</b>%s\n", cid, title, roomLink))
			}
			user.mu.RUnlock()
		}
		sb.WriteString("\n<i>Для создания портала:</i> `bridge-chat <chatID>`")
		sendEncryptedNotice(ctx, replyRoom, sb.String())
	}
	return pendingContactUIDs
}

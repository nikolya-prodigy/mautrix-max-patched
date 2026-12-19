package bridge

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

func syncChatMapMetadata(ctx context.Context, u *User, payloadMap map[string]interface{}) (int64, map[string]interface{}) {
	cm, ok := payloadMap["chat"].(map[string]interface{})
	if !ok || cm == nil {
		return 0, nil
	}
	targetCID := parseMaxInt64(cm["id"])
	if targetCID == 0 {
		targetCID = parseMaxInt64(cm["cid"])
	}
	if targetCID == 0 {
		targetCID = parseMaxInt64(payloadMap["chatId"])
	}
	if rawType, _ := cm["type"].(string); rawType == "GROUP" || rawType == "CHANNEL" || rawType == "CHAT" {
		if targetCID > 0 {
			targetCID = -targetCID
		}
	}
	var rID id.RoomID
	if u != nil {
		rID = u.GetPortalRoom(targetCID)
		if rID == "" && targetCID < 0 && !AppConfig.Sync.ManualPortals {
			rID = u.GetPortalRoom(-targetCID)
		}
	}
	if rID != "" {
		syncChatPinnedMessage(ctx, u, targetCID, rID, cm)
	}
	chatLink := parseMaxString(cm["link"])
	if chatLink == "" {
		chatLink = parseMaxString(cm["chatLink"])
	}
	if chatLink == "" {
		if sName := parseMaxString(cm["shortName"]); sName != "" {
			chatLink = "https://max.ru/" + strings.TrimPrefix(sName, "@")
		}
	}
	if u != nil && chatLink != "" {
		u.SetPortalLink(targetCID, chatLink)
	}
	return targetCID, cm
}

// handleOpcodeHistory handles passive Opcode 33/49 responses (e.g. FocusChat),
// refreshing chat metadata such as pinned messages and invite links without triggering backfill.
func handleOpcodeHistory(ctx context.Context, u *User, pkt *maxgo.Packet) {
	if u == nil || pkt == nil {
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}
	syncChatMapMetadata(ctx, u, payloadMap)
}

// processHistoryResponse synchronously imports a GetMessagesSync (Opcode 49) response,
// batch-resolving sender/reply profiles first and replaying messages in chronological order under the chat lock.
func processHistoryResponse(ctx context.Context, u *User, requestedChatID int64, replyRoom id.RoomID, pkt *maxgo.Packet) {
	if u == nil || pkt == nil {
		log.Printf("[processHistoryResponse] Packet or user is nil, ignoring")
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}

	log.Printf("[Opcode33/49 GetMessagesSync] raw payload keys: %v", func() []string {
		keys := make([]string, 0, len(payloadMap))
		for k := range payloadMap {
			keys = append(keys, k)
		}
		return keys
	}())

	u.mu.RLock()
	myViewerID := u.MaxViewerID
	u.mu.RUnlock()

	metaCID, chatMap := syncChatMapMetadata(ctx, u, payloadMap)

	targetChatID := requestedChatID
	if targetChatID == 0 {
		targetChatID = parseMaxInt64(payloadMap["chatId"])
	}
	if targetChatID == 0 {
		targetChatID = metaCID
	}
	if isSavedMessagesChatIDForUser(u, targetChatID) {
		if sID := getSavedMessagesChatIDForUser(u); sID != 0 {
			targetChatID = sID
		}
	}
	if targetChatID == 0 {
		log.Printf("[Opcode33/49 GetMessagesSync] WARNING: Cannot resolve ChatID for response Seq=%d, skipping history", pkt.Seq)
		return
	}

	if AppConfig.Sync.ManualPortals && u.GetPortalRoom(targetChatID) == "" {
		return
	}
	unlockChat := lockUserChat(u, targetChatID)
	defer unlockChat()

	var foundHistory bool
	for _, fieldName := range []string{"messages", "history", "items", "msgs"} {
		val, exists := payloadMap[fieldName]
		if !exists {
			continue
		}

		msgs, ok := val.([]interface{})
		if !ok || len(msgs) == 0 {
			continue
		}
		foundHistory = true
		log.Printf("[Opcode33/49] Found %d messages in field '%s'", len(msgs), fieldName)

		type historyItem struct {
			msgMap       map[string]interface{}
			msgID        int64
			msgTime      int64
			dialogChatID int64
		}

		historyList := make([]historyItem, 0, len(msgs))
		unknownUIDSet := make(map[int64]bool)

		for _, m := range msgs {
			msgMap, ok := m.(map[string]interface{})
			if !ok {
				continue
			}
			dialogChatID := parseMaxInt64(msgMap["chatId"])
			if dialogChatID == 0 {
				dialogChatID = targetChatID
			}
			if isSavedMessagesChatIDForUser(u, dialogChatID) {
				if sID := getSavedMessagesChatIDForUser(u); sID != 0 {
					dialogChatID = sID
				}
			}
			if AppConfig.Sync.ManualPortals {
				if targetChatID < 0 && dialogChatID == -targetChatID {
					dialogChatID = targetChatID
				}
				if dialogChatID != targetChatID {
					continue
				}
			}
			if dialogChatID == 0 {
				continue
			}
			msgID := parseMaxInt64(msgMap["id"])
			msgTime := parseMaxInt64(msgMap["time"])
			if msgTime == 0 {
				msgTime = parseMaxInt64(msgMap["date"])
			}
			senderID := parseMaxInt64(msgMap["sender"])
			if senderID > 0 && senderID != myViewerID {
				if dialogChatID > 0 {
					if _, known := chatToUserID.Load(dialogChatID); !known {
						chatToUserID.Store(dialogChatID, senderID)
						log.Printf("[Opcode33/49→UserID] 1-on-1 chatID=%d → userID=%d", dialogChatID, senderID)
					}
					u.ChatToUserID.Store(dialogChatID, senderID)
				}
				unknownUIDSet[senderID] = true
			}
			if linkMap, ok := msgMap["link"].(map[string]interface{}); ok && linkMap != nil {
				if linkMsg, ok := linkMap["message"].(map[string]interface{}); ok && linkMsg != nil {
					if linkSender := parseMaxInt64(linkMsg["sender"]); linkSender > 0 && linkSender != myViewerID {
						unknownUIDSet[linkSender] = true
					}
				}
			}

			historyList = append(historyList, historyItem{
				msgMap:       msgMap,
				msgID:        msgID,
				msgTime:      msgTime,
				dialogChatID: dialogChatID,
			})
		}

		if len(unknownUIDSet) > 0 {
			uids := make([]int64, 0, len(unknownUIDSet))
			for uid := range unknownUIDSet {
				uids = append(uids, uid)
			}
			resolveContactsBatchForUser(ctx, u, uids)
		}

		// Sort oldest to newest for chronological replay.
		sort.SliceStable(historyList, func(i, j int) bool {
			if historyList[i].msgTime != historyList[j].msgTime {
				return historyList[i].msgTime < historyList[j].msgTime
			}
			return historyList[i].msgID < historyList[j].msgID
		})

		targetRoomID := u.GetPortalRoom(targetChatID)

		var addedCount, updatedCount, skippedCount int
		for _, item := range historyList {
			cID := item.dialogChatID
			if isSavedMessagesChatIDForUser(u, cID) {
				if sID := getSavedMessagesChatIDForUser(u); sID != 0 {
					cID = sID
				}
			}
			if cID != 0 {
				msgID := item.msgID
				existingEvtID := getEventIDForMaxMsgID(msgID, targetRoomID)
				oldTextVal, _ := lastEditedTexts.Load(msgID)

				simulatedPayload := map[string]interface{}{
					"chatId":      maxgo.NewMaxID(cID),
					"message":     item.msgMap,
					"force_fresh": false,
				}
				simulatedPkt := &maxgo.Packet{
					Opcode:  maxgo.OpcodeRecvMessage,
					Payload: simulatedPayload,
				}
				// Replay synchronously to preserve strict message ordering.
				handleOpcodeMessage(ctx, u, simulatedPkt)

				newEvtID := getEventIDForMaxMsgID(msgID, targetRoomID)
				newTextVal, _ := lastEditedTexts.Load(msgID)
				if existingEvtID == "" {
					if newEvtID != "" {
						addedCount++
					}
				} else if oldTextVal != newTextVal {
					updatedCount++
				} else {
					skippedCount++
				}
			}
		}
		log.Printf("[Backfill Complete] Total items: %d, Added: %d, Updated: %d, Skipped: %d", len(historyList), addedCount, updatedCount, skippedCount)

		// Re-sync pinned message now that history messages exist in Matrix.
		if targetRoomID != "" {
			syncChatPinnedMessage(ctx, u, targetChatID, targetRoomID, chatMap)
		}

		chatTitle := ""
		if isSavedMessagesChatIDForUser(u, targetChatID) {
			chatTitle = SavedMessagesTitle
		} else {
			chatTitle = getContactTitleForUser(u, targetChatID)
		}
		if chatTitle == "" {
			chatTitle = fmt.Sprintf("Chat %d", targetChatID)
		}

		var reportSB strings.Builder
		reportSB.WriteString("<b>Синхронизация истории завершена</b><br/>")
		reportSB.WriteString(fmt.Sprintf("Комната: <b>%s</b><br/>", chatTitle))

		if addedCount > 0 || updatedCount > 0 {
			reportSB.WriteString(fmt.Sprintf("• Проверено в MAX: %d<br/>", len(historyList)))
			if addedCount > 0 {
				reportSB.WriteString(fmt.Sprintf("• Добавлено новых: %d<br/>", addedCount))
			}
			if updatedCount > 0 {
				reportSB.WriteString(fmt.Sprintf("• Обновлено (изменено в MAX): %d<br/>", updatedCount))
			}
			if skippedCount > 0 {
				reportSB.WriteString(fmt.Sprintf("• Уже было в комнате: %d", skippedCount))
			}
		} else {
			reportSB.WriteString(fmt.Sprintf("Все проверенные сообщения (%d) уже есть в комнате.", len(historyList)))
		}

		reportHTML := reportSB.String()
		if replyRoom != "" {
			sendEncryptedMessage(ctx, replyRoom, reportHTML)
		}

		break
	}

	if !foundHistory && replyRoom != "" {
		chatTitle := ""
		if isSavedMessagesChatIDForUser(u, targetChatID) || targetChatID == 0 {
			chatTitle = SavedMessagesTitle
		} else {
			chatTitle = getContactTitleForUser(u, targetChatID)
		}
		if chatTitle == "" {
			chatTitle = fmt.Sprintf("Chat %d", targetChatID)
		}
		sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("В чате <b>«%s»</b> нет сообщений для синхронизации.", chatTitle))
	}
}

// handleOpcodeSendResponse handles SendMessage acknowledgments (Opcode 64),
// mapping CID -> EventID -> MAX MsgID and initializing portals for newly created chats.
func handleOpcodeSendResponse(ctx context.Context, u *User, pkt *maxgo.Packet) {
	if u == nil {
		log.Printf("[handleOpcodeSendResponse] Packet received without user context, ignoring")
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}

	// Handle newly created chat objects returned for CONTROL "new" dialogs.
	if chatMap, okChat := payloadMap["chat"].(map[string]interface{}); okChat {
		newChatID := parseMaxInt64(chatMap["id"])
		log.Printf("[MAX Chat Created on Server] New ChatID=%d (type=%v)", newChatID, chatMap["type"])
		if newChatID != 0 {
			var pending *PendingSearchResult

			if msgMap, okMsg := payloadMap["message"].(map[string]interface{}); okMsg {
				recvCID := parseMaxInt64(msgMap["cid"])
				if pVal, okP := pendingCreateDialogs.LoadAndDelete(recvCID); okP {
					pending = pVal.(*PendingSearchResult)
				}
			}

			if pending == nil {
				if partsMap, okP := chatMap["participants"].(map[string]interface{}); okP {
					for uidStr := range partsMap {
						uid := parseMaxInt64(uidStr)
						if pVal, okU := pendingUsersToDialog.LoadAndDelete(uid); okU {
							pending = pVal.(*PendingSearchResult)
							break
						}
					}
				}
			}

			if pending != nil {
				chatToUserID.Store(newChatID, pending.ContactID)
				if !AppConfig.Sync.IsolateContacts {
					contactNames.Store(newChatID, pending.ContactName)
				}
				if u != nil {
					u.mu.Lock()
					u.PortalTitles[newChatID] = pending.ContactName
					u.PortalAvatars[newChatID] = pending.AvatarURL
					u.mu.Unlock()
					u.SavePortal(newChatID)
				}

				pRoomID := openPortalRoom(ctx, as, u, newChatID, pending.ContactName, "DIALOG", "")
				if pRoomID != "" {
					if AppConfig.Bridge.AvatarBadge {
						go SetBadgedRoomAvatar(ctx, as, newChatID, pending.AvatarURL, pending.ContactName, pRoomID)
					}
					var userMXID id.UserID
					if u != nil {
						userMXID = u.MXID
					}
					if userMXID != "" {
						_, _ = as.BotIntent().InviteUser(ctx, pRoomID, &mautrix.ReqInviteUser{
							UserID: userMXID,
						})
					}
					sendEncryptedNotice(ctx, pending.ReplyRoom, fmt.Sprintf("Комната для пользователя <b>«%s»</b> создана (<a href=\"https://matrix.to/#/%s\">перейти</a>).", pending.ContactName, pRoomID))
				}
			}
		}
	}

	msgMap, ok2 := payloadMap["message"].(map[string]interface{})
	if !ok2 {
		return
	}
	msgID := parseMaxInt64(msgMap["id"])
	recvCID := parseMaxInt64(msgMap["cid"])

	if recvCID != 0 && msgID != 0 {
		sentCIDs.Store(recvCID, true)
		if evtIDVal, ok := cidToEventID.Load(recvCID); ok {
			if evtID, ok := evtIDVal.(id.EventID); ok {
				chatID := parseMaxInt64(payloadMap["chatId"])
				var pRoomID id.RoomID
				if u != nil {
					pRoomID = u.GetPortalRoom(chatID)
				}

				storeMsgIDMapping(evtID, msgID, pRoomID)
				if textStr, okT := msgMap["text"].(string); okT && textStr != "" {
					lastEditedTexts.Store(msgID, textStr)
				}
				if pRoomID != "" {
					processedMsgIDs.Store(fmt.Sprintf("%s_%d", pRoomID, msgID), true)
				}
				if chatID != 0 && u != nil {
					u.mu.Lock()
					u.PortalLastEvent[chatID] = evtID
					u.mu.Unlock()
				}
				log.Printf("[Opcode 64 Response Mapped] Matrix EventID %s -> MAX MsgID %d (via CID %d)", evtID, msgID, recvCID)
			}
		}
	}
}

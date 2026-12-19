package bridge

import (
	"context"
	"log"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/id"
)

// handleOpcodeReaction handles incoming MAX reactions (Opcodes 155, 156, 178).
func handleOpcodeReaction(ctx context.Context, u *User, pkt *maxgo.Packet) {
	if u == nil {
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}

	chatID := parseMaxInt64(payloadMap["chatId"])
	msgID := parseMaxInt64(payloadMap["messageId"])

	type reactionItem struct {
		Emoji string
		IsOur bool
	}
	var reactionsToSync []reactionItem
	var isOurReaction bool

	// Check reactionInfo structure (Opcode 156 / 178).
	if rInfo, ok := payloadMap["reactionInfo"].(map[string]interface{}); ok && rInfo != nil {
		yourRxn := ""
		if y, ok := rInfo["yourReaction"].(string); ok && y != "" {
			yourRxn = y
			isOurReaction = true
			reactionsToSync = append(reactionsToSync, reactionItem{Emoji: y, IsOur: true})
		}
		if counters, ok := rInfo["counters"].([]interface{}); ok {
			for _, c := range counters {
				if cMap, ok := c.(map[string]interface{}); ok {
					if r, ok := cMap["reaction"].(string); ok && r != "" {
						count := parseMaxInt64(cMap["count"])
						if count > 0 && r != yourRxn {
							reactionsToSync = append(reactionsToSync, reactionItem{Emoji: r, IsOur: false})
						}
					}
				}
			}
		}
	} else if counters, ok := payloadMap["counters"].([]interface{}); ok && len(counters) > 0 {
		// Direct counters array (Opcode 155 reaction push).
		for _, c := range counters {
			if cMap, ok := c.(map[string]interface{}); ok {
				if r, ok := cMap["reaction"].(string); ok && r != "" {
					count := parseMaxInt64(cMap["count"])
					if count > 0 {
						reactionsToSync = append(reactionsToSync, reactionItem{Emoji: r, IsOur: false})
					}
				}
			}
		}
	} else if rMap, ok := payloadMap["reaction"].(map[string]interface{}); ok && rMap != nil {
		if idVal, ok := rMap["id"].(string); ok && idVal != "" {
			isOurReaction = true
			reactionsToSync = append(reactionsToSync, reactionItem{Emoji: idVal, IsOur: true})
		}
	}

	totalCount := parseMaxInt64(payloadMap["totalCount"])
	if totalCount == 0 && len(payloadMap) > 0 && len(reactionsToSync) == 0 {
		if countersVal, hasCounters := payloadMap["counters"].([]interface{}); hasCounters && len(countersVal) == 0 {
			reactionsToSync = append(reactionsToSync, reactionItem{Emoji: "", IsOur: false})
		}
	}

	if isSavedMessagesChatIDForUser(u, chatID) || chatID == 0 {
		if sID := getSavedMessagesChatIDForUser(u); sID != 0 {
			chatID = sID
		}
	}

	if chatID != 0 && msgID != 0 {
		cType := "DIALOG"
		if u != nil {
			if ct := u.GetPortalChatType(chatID); ct != "" {
				cType = ct
			}
		}
		if AppConfig.Sync.ManualPortals {
			if u.GetPortalRoom(chatID) == "" {
				return
			}
		} else if cType == "GROUP" || cType == "CHANNEL" {
			if chatID > 0 {
				chatID = -chatID
			}
		} else if chatID > 0 && u != nil && u.GetPortalRoom(-chatID) != "" {
			chatID = -chatID
			if ct := u.GetPortalChatType(chatID); ct != "" {
				cType = ct
			} else {
				cType = "GROUP"
			}
		}

		pRoomID := getOrCreatePortalRoom(ctx, as, u, chatID, getContactTitleForUser(u, chatID), cType, "")
		if pRoomID == "" && AppConfig.Sync.ManualPortals {
			return
		}
		if pRoomID == "" && u != nil {
			pRoomID = u.GetPortalRoom(chatID)
		}
		if pRoomID == "" {
			pRoomID = getRoomIDForMaxMsgID(msgID)
		}

		targetEvtID := getEventIDForMaxMsgID(msgID, pRoomID)
		if targetEvtID == "" && !AppConfig.Sync.ManualPortals {
			targetEvtID = getEventIDForMaxMsgID(msgID)
			if pRoomID == "" {
				pRoomID = getRoomIDForMaxMsgID(msgID)
			}
		}

		if targetEvtID != "" {
			var reactorUID int64
			for _, k := range []string{"userId", "senderId", "sender", "fromId", "from", "actorId"} {
				if idVal := parseMaxInt64(payloadMap[k]); idVal > 0 {
					reactorUID = idVal
					break
				}
			}

			if len(reactionsToSync) == 0 && totalCount == 0 {
				var rxnIntent *appservice.IntentAPI
				if isOurReaction {
					var targetMXID id.UserID
					if u != nil {
						targetMXID = u.MXID
					}
					if targetMXID != "" {
						rxnIntent = as.Intent(targetMXID)
					}
				} else {
					rxnIntent = as.BotIntent()
				}
				syncReactionWithMatrix(ctx, pRoomID, targetEvtID, msgID, chatID, "", rxnIntent, isOurReaction)
				return
			}

			for _, rxn := range reactionsToSync {
				var rxnIntent *appservice.IntentAPI
				if rxn.IsOur {
					var targetMXID id.UserID
					if u != nil {
						targetMXID = u.MXID
					}
					if targetMXID != "" {
						rxnIntent = as.Intent(targetMXID)
					}
				} else if reactorUID > 0 {
					rxnIntent = passiveRoomGhost(ctx, reactorUID, pRoomID)
					if rxnIntent == nil {
						rxnIntent = as.BotIntent()
					}
				} else if cType == "GROUP" || chatID < 0 {
					// In groups without an explicit author, attribute the reaction to the bridge bot.
					rxnIntent = as.BotIntent()
				} else {
					// Resolve peer user ID for 1-on-1 dialogs.
					ghostID := chatID
					if u != nil {
						if mappedUID, ok := u.ChatToUserID.Load(chatID); ok {
							if uid, okUID := mappedUID.(int64); okUID && uid > 0 {
								ghostID = uid
							}
						}
						if ghostID == chatID && u.MaxViewerID != 0 && chatID > 0 {
							partnerID := u.MaxViewerID ^ chatID
							if partnerID != 0 {
								ghostID = partnerID
							}
						}
					}
					if ghostID == chatID {
						if mappedUID, ok := chatToUserID.Load(chatID); ok {
							if uid, okUID := mappedUID.(int64); okUID && uid > 0 {
								ghostID = uid
							}
						}
					}
					rxnIntent = passiveRoomGhost(ctx, ghostID, pRoomID)
					if rxnIntent == nil {
						rxnIntent = as.BotIntent()
					}
				}

				log.Printf("[MAX Reaction Opcode=%d] Syncing reaction %q on msgID=%d (targetEvt=%s) via %s in ChatID=%d (room=%s)",
					pkt.Opcode, rxn.Emoji, msgID, targetEvtID, rxnIntent.UserID, chatID, pRoomID)
				syncReactionWithMatrix(ctx, pRoomID, targetEvtID, msgID, chatID, rxn.Emoji, rxnIntent, rxn.IsOur)
			}
		} else {
			log.Printf("[MAX Reaction Recv Opcode=%d] Target msgID %d not mapped to Matrix EventID in room %s", pkt.Opcode, msgID, pRoomID)
		}
	}
}

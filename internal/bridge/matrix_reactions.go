package bridge

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"

	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/id"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

type reactionRecord struct {
	ChatID   int64
	MaxMsgID int64
	Emoji    string
}

var (
	reactionMap        sync.Map // id.EventID -> reactionRecord
	activeReactions    sync.Map // "maxMsgID_emoji_userID" -> id.EventID
	lastUserReaction   sync.Map // "maxMsgID_senderMXID" -> emoji
	userReactionEvents sync.Map // "maxMsgID_senderMXID" -> id.EventID
)

func handleOutgoingMatrixReaction(ctx context.Context, user *User, roomID id.RoomID, targetChatID int64, targetEventID id.EventID, emoji string, reactionEventID id.EventID) {
	go func(targetUser *User, rID id.RoomID, chatID int64, targetEvtID id.EventID, key string, rxnEvtID id.EventID) {
		maxMsgID := getMaxMsgIDForEventID(targetEvtID)
		if maxMsgID == 0 {
			log.Printf("[Matrix -> MAX Reaction] Could not find MAX msgID for target event %s", targetEvtID)
			return
		}
		var userMXID id.UserID
		if targetUser != nil {
			userMXID = targetUser.MXID
		}
		userKey := fmt.Sprintf("%d_%s", maxMsgID, userMXID)

		// Automatically redact the user's previous reaction when setting a new one.
		if prevEvtVal, ok := userReactionEvents.Load(userKey); ok && prevEvtVal != nil {
			prevEvtID := prevEvtVal.(id.EventID)
			if prevEvtID != "" && prevEvtID != rxnEvtID {
				_, _ = as.BotIntent().RedactEvent(ctx, rID, prevEvtID)
				log.Printf("[Matrix Self Redact Old] Redacted old reaction %s on msgID %d in room %s", prevEvtID, maxMsgID, rID)
			}
		}

		if rxnEvtID != "" {
			userReactionEvents.Store(userKey, rxnEvtID)
			reactionMap.Store(rxnEvtID, reactionRecord{ChatID: chatID, MaxMsgID: maxMsgID, Emoji: key})
			activeKey := fmt.Sprintf("%d_%s_%s", maxMsgID, key, userMXID)
			activeReactions.Store(activeKey, rxnEvtID)
		}
		lastUserReaction.Store(userKey, key)

		// Strip trailing counter suffix when clicking a channel counter pill (e.g. "<emoji> 48").
		cleanKey := key
		if parts := strings.Fields(key); len(parts) > 0 {
			cleanKey = parts[0]
		}

		if AppConfig.Sync.OutboxTTLSeconds > 0 && targetUser != nil {
			targetUser.submitDelivery(ctx, OutboxItem{Type: OutboxTypeReaction, ChatID: chatID, TargetEventID: targetEvtID, Emoji: cleanKey, MatrixEvtID: rxnEvtID, RoomID: rID})
			return
		}
		var client *maxgo.Client
		if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
			client = targetUser.MaxClient
		}
		if client != nil && client.IsConnected() {
			err := client.SendReaction(chatID, maxMsgID, cleanKey)
			if err != nil {
				log.Printf("[Matrix -> MAX Reaction ERROR] SendReaction failed: %v", err)
			} else {
				log.Printf("[Matrix -> MAX Reaction SUCCESS] Sent reaction %s to MAX ChatID=%d MsgID=%d", cleanKey, chatID, maxMsgID)
			}
		} else {
			if targetUser != nil && targetUser.IsAuthed {
				targetUser.EnqueueOutbox(OutboxItem{
					Type:        OutboxTypeReaction,
					ChatID:      chatID,
					MaxMsgID:    maxMsgID,
					Emoji:       cleanKey,
					MatrixEvtID: rxnEvtID,
					RoomID:      rID,
				})
				log.Printf("[Matrix -> MAX Reaction] Enqueued reaction %s to ChatID=%d MsgID=%d in Outbox", cleanKey, chatID, maxMsgID)
			}
		}
	}(user, roomID, targetChatID, targetEventID, emoji, reactionEventID)
}

func handleOutgoingMatrixRedaction(ctx context.Context, user *User, roomID id.RoomID, targetChatID int64, redactEventID id.EventID) {
	if AppConfig.Sync.OutboxTTLSeconds > 0 && user != nil && user.DB != nil {
		cancelled, err := user.cancelEvent(roomID, targetChatID, redactEventID)
		if err != nil {
			sendEncryptedNotice(ctx, roomID, "Не удалось проверить отмену отправки. Проверьте чат в MAX.")
			return
		}
		if cancelled {
			return
		}
	}
	go func(targetUser *User, rID id.RoomID, chatID int64, redactEvtID id.EventID) {
		var client *maxgo.Client
		if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
			client = targetUser.MaxClient
		}
		var userMXID id.UserID
		if targetUser != nil {
			userMXID = targetUser.MXID
		}

		if recVal, ok := reactionMap.LoadAndDelete(redactEvtID); ok {
			rec := recVal.(reactionRecord)
			userKey := fmt.Sprintf("%d_%s", rec.MaxMsgID, userMXID)
			activeKey := fmt.Sprintf("%d_%s_%s", rec.MaxMsgID, rec.Emoji, userMXID)
			activeReactions.Delete(activeKey)

			currentVal, hasCurrent := lastUserReaction.Load(userKey)
			if hasCurrent && currentVal.(string) != rec.Emoji {
				log.Printf("[Matrix Redact Skip] Redacted reaction %s was replaced by %s on msgID %d, skipping remove from MAX",
					rec.Emoji, currentVal.(string), rec.MaxMsgID)
				return
			}
			lastUserReaction.Delete(userKey)
			userReactionEvents.Delete(userKey)

			if client != nil && client.IsConnected() {
				err := client.SendReaction(rec.ChatID, rec.MaxMsgID, "")
				if err != nil {
					log.Printf("[Matrix -> MAX Redaction ERROR] SendReaction (remove) failed: %v", err)
				} else {
					log.Printf("[Matrix -> MAX Redaction SUCCESS] Removed reaction %s from MAX ChatID=%d MsgID=%d", rec.Emoji, rec.ChatID, rec.MaxMsgID)
				}
			}
			return
		}

		maxMsgID := getMaxMsgIDForEventID(redactEvtID)
		if maxMsgID != 0 {
			log.Printf("[Matrix -> MAX Delete Message] EventID %s mapped to MAX msgID %d in ChatID %d", redactEvtID, maxMsgID, chatID)
			if client != nil && client.IsConnected() {
				err := client.DeleteMessage(chatID, maxMsgID)
				if err != nil {
					log.Printf("[Matrix -> MAX Delete Message ERROR] %v", err)
				} else {
					log.Printf("[Matrix -> MAX Delete Message SUCCESS] Deletion sent for msgID %d in ChatID %d", maxMsgID, chatID)
				}
			}
		} else {
			log.Printf("[Matrix -> MAX Redaction] Unknown event ID %s for redaction (neither reaction nor mapped msgID)", redactEvtID)
		}
	}(user, roomID, targetChatID, redactEventID)
}

func syncReactionWithMatrix(ctx context.Context, roomID id.RoomID, targetEventID id.EventID, maxMsgID int64, chatID int64, emoji string, ghost *appservice.IntentAPI, isOurReaction bool) {
	sendIntent := as.BotIntent()
	if ghost != nil {
		sendIntent = ghost
	}
	userSuffix := fmt.Sprintf("_%s", sendIntent.UserID)
	msgPrefix := fmt.Sprintf("%d_", maxMsgID)

	if emoji != "" {
		key := fmt.Sprintf("%d_%s_%s", maxMsgID, emoji, sendIntent.UserID)
		if _, exists := activeReactions.Load(key); exists {
			log.Printf("[Reaction Sync Skip] Reaction %s on maxMsgID=%d from %s already exists in Matrix", emoji, maxMsgID, sendIntent.UserID)
			return
		}

		// Redact prior reactions by this sender on the same message:
		// own reactions replace any previous reaction; channel counters replace only the same emoji.
		emojiBase := emoji
		if parts := strings.Fields(emoji); len(parts) > 0 {
			emojiBase = parts[0]
		}
		activeReactions.Range(func(k, v interface{}) bool {
			kStr, ok1 := k.(string)
			evtID, ok2 := v.(id.EventID)
			if ok1 && ok2 && strings.HasPrefix(kStr, msgPrefix) && strings.HasSuffix(kStr, userSuffix) && kStr != key {
				shouldRedact := isOurReaction
				if !shouldRedact {
					parts := strings.Split(kStr, "_")
					if len(parts) >= 3 {
						oldKey := parts[1]
						oldBase := oldKey
						if oldParts := strings.Fields(oldKey); len(oldParts) > 0 {
							oldBase = oldParts[0]
						}
						if oldBase == emojiBase {
							shouldRedact = true
						}
					}
				}
				if shouldRedact {
					_, err := sendIntent.RedactEvent(ctx, roomID, evtID)
					if err == nil {
						log.Printf("[Ghost Redact Replaced] Redacted old reaction event %s in room %s", evtID, roomID)
					}
					activeReactions.Delete(kStr)
				}
			}
			return true
		})

		rxnEvtID := sendGhostE2EEReaction(ctx, roomID, targetEventID, emoji, sendIntent, 0)
		if rxnEvtID != "" {
			activeReactions.Store(key, rxnEvtID)
			if isOurReaction {
				reactionMap.Store(rxnEvtID, reactionRecord{ChatID: chatID, MaxMsgID: maxMsgID, Emoji: emoji})
				userMXID := sendIntent.UserID
				if userMXID == "" {
					if u := findUserByRoomID(roomID); u != nil {
						userMXID = u.MXID
					}
				}
				userKey := fmt.Sprintf("%d_%s", maxMsgID, userMXID)
				lastUserReaction.Store(userKey, emoji)
				userReactionEvents.Store(userKey, rxnEvtID)
			}
		}
	} else {
		// Reaction removed completely.
		activeReactions.Range(func(k, v interface{}) bool {
			kStr, ok1 := k.(string)
			evtID, ok2 := v.(id.EventID)
			if ok1 && ok2 && strings.HasPrefix(kStr, msgPrefix) && strings.HasSuffix(kStr, userSuffix) {
				_, err := sendIntent.RedactEvent(ctx, roomID, evtID)
				if err != nil {
					log.Printf("[Ghost Redact Error] Failed to redact reaction event %s: %v", evtID, err)
				} else {
					log.Printf("[Ghost Redact SUCCESS] Redacted reaction event %s in room %s", evtID, roomID)
				}
				activeReactions.Delete(kStr)
			}
			return true
		})
		if isOurReaction {
			userMXID := sendIntent.UserID
			if userMXID == "" {
				if u := findUserByRoomID(roomID); u != nil {
					userMXID = u.MXID
				}
			}
			userKey := fmt.Sprintf("%d_%s", maxMsgID, userMXID)
			lastUserReaction.Delete(userKey)
			userReactionEvents.Delete(userKey)
		}
	}
}

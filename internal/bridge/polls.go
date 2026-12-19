package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

// ActivePollItem tracks an active MAX poll for periodic vote updates.
type ActivePollItem struct {
	ChatID    int64      `json:"ChatID"`
	MessageID int64      `json:"MessageID"`
	PollID    int64      `json:"PollID"`
	SenderID  int64      `json:"SenderID"`
	EventID   id.EventID `json:"EventID,omitempty"`
	LastSeen  time.Time  `json:"LastSeen"`
}

var activePolls sync.Map // map[int64]ActivePollItem (key: MessageID)

func loadActivePolls() {
	if globalDB != nil {
		list, err := globalDB.GetAllActivePolls()
		if err == nil && len(list) > 0 {
			for _, item := range list {
				if item.MessageID != 0 && item.PollID != 0 {
					activePolls.Store(item.MessageID, item)
				}
			}
			log.Printf("[Active Polls Loaded] Restored %d active polls from database", len(list))
			return
		}
	}

	// One-time migration fallback from legacy polls.json.
	pPath := getDataFilePath("polls.json")
	data, err := os.ReadFile(pPath)
	if err == nil && len(data) > 0 {
		var list []ActivePollItem
		if err := json.Unmarshal(data, &list); err == nil {
			for _, item := range list {
				if item.MessageID != 0 && item.PollID != 0 {
					activePolls.Store(item.MessageID, item)
					if globalDB != nil {
						_ = globalDB.SaveActivePoll(item)
					}
				}
			}
			log.Printf("[Active Polls Loaded] Migrated %d active polls from %s to database", len(list), pPath)
			_ = os.Rename(pPath, pPath+".bak")
		}
	}
}

// registerActivePoll adds a poll to the active tracking registry.
func registerActivePoll(chatID, msgID, pollID, senderID int64, evtID id.EventID) {
	if chatID == 0 || msgID == 0 || pollID == 0 {
		return
	}
	if evtID == "" {
		evtID = getEventIDForMaxMsgID(msgID)
	}
	item := ActivePollItem{
		ChatID:    chatID,
		MessageID: msgID,
		PollID:    pollID,
		SenderID:  senderID,
		EventID:   evtID,
		LastSeen:  time.Now(),
	}
	activePolls.Store(msgID, item)
	if globalDB != nil {
		_ = globalDB.SaveActivePoll(item)
	}
	log.Printf("[Active Poll Registered] ChatID=%d, MsgID=%d, PollID=%d, SenderID=%d, EventID=%s", chatID, msgID, pollID, senderID, evtID)
}

// unregisterActivePoll removes a poll from the active tracking registry.
func unregisterActivePoll(msgID int64) {
	if msgID == 0 {
		return
	}
	if _, loaded := activePolls.LoadAndDelete(msgID); loaded {
		if globalDB != nil {
			_ = globalDB.DeleteActivePoll(msgID)
		}
		log.Printf("[Active Poll Unregistered] MsgID=%d", msgID)
	}
}

func formatVotesCount(n int64) string {
	absN := n
	if absN < 0 {
		absN = -absN
	}
	m100 := absN % 100
	m10 := absN % 10
	if m10 == 1 && m100 != 11 {
		return fmt.Sprintf("%d голос", n)
	} else if (m10 >= 2 && m10 <= 4) && (m100 < 10 || m100 >= 20) {
		return fmt.Sprintf("%d голоса", n)
	}
	return fmt.Sprintf("%d голосов", n)
}

// formatCanonicalPollText renders poll options with vote counts and percentages.
func formatCanonicalPollText(title string, answers []interface{}, state map[string]interface{}, currentViewerID int64) string {
	var pollSB strings.Builder
	if title != "" {
		pollSB.WriteString(fmt.Sprintf("<b>Опрос: %s</b>\n", title))
	} else {
		pollSB.WriteString("<b>Опрос</b>\n")
	}

	totalVotes := int64(0)
	resultsByAnswerID := make(map[int64]map[string]interface{})

	if state != nil {
		totalVotes = parseMaxInt64(state["total"])
		if resultList, ok := state["result"].([]interface{}); ok {
			for _, resItem := range resultList {
				if resMap, ok := resItem.(map[string]interface{}); ok {
					aID := parseMaxInt64(resMap["answerId"])
					resultsByAnswerID[aID] = resMap
				}
			}
		}
	}

	for idx, opt := range answers {
		if optMap, ok := opt.(map[string]interface{}); ok {
			optTitle := parseMaxString(optMap["text"])
			if optTitle == "" {
				optTitle = parseMaxString(optMap["title"])
			}
			aID := parseMaxInt64(optMap["answerId"])
			if aID == 0 {
				aID = int64(idx + 1)
			}

			voteCount := parseMaxInt64(optMap["count"])
			if voteCount == 0 {
				voteCount = parseMaxInt64(optMap["votes"])
			}
			if voteCount == 0 {
				voteCount = parseMaxInt64(optMap["voteCount"])
			}

			rate := int64(0)
			isOurChoice := false

			if resMap, found := resultsByAnswerID[aID]; found {
				if vc := parseMaxInt64(resMap["voteCount"]); vc > 0 {
					voteCount = vc
				}
				rate = parseMaxInt64(resMap["rate"])
				if optFlag := parseMaxInt64(resMap["options"]); (optFlag & maxgo.PollOptionVoted) != 0 {
					isOurChoice = true
				}
				if !isOurChoice {
					if vList, ok := resMap["votes"].([]interface{}); ok {
						for _, v := range vList {
							if vMap, ok := v.(map[string]interface{}); ok {
								if parseMaxInt64(vMap["userId"]) == currentViewerID {
									isOurChoice = true
									break
								}
							}
						}
					}
				}
			}

			var optSB strings.Builder
			optSB.WriteString(fmt.Sprintf("%d. %s", idx+1, optTitle))
			if len(resultsByAnswerID) > 0 {
				if totalVotes > 0 {
					optSB.WriteString(fmt.Sprintf(" — %d%% (%s)", rate, formatVotesCount(voteCount)))
				} else if voteCount > 0 {
					optSB.WriteString(fmt.Sprintf(" (%s)", formatVotesCount(voteCount)))
				}
				if isOurChoice {
					optSB.WriteString(" • ваш выбор")
				}
			}
			pollSB.WriteString(optSB.String() + "\n")
		} else if optStr, ok := opt.(string); ok && optStr != "" {
			pollSB.WriteString(fmt.Sprintf("%d. %s\n", idx+1, optStr))
		}
	}

	if totalVotes > 0 {
		if len(resultsByAnswerID) > 0 {
			pollSB.WriteString(fmt.Sprintf("\nВсего: %s", formatVotesCount(totalVotes)))
		} else {
			pollSB.WriteString(fmt.Sprintf("\nВсего: %s (результаты скрыты до голосования)", formatVotesCount(totalVotes)))
		}
	}

	return strings.TrimSpace(pollSB.String())
}

// handleOpcodePollUpdates handles poll update responses (Opcode 306).
func handleOpcodePollUpdates(ctx context.Context, u *User, pkt *maxgo.Packet) {
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}

	pollsList, okPolls := payloadMap["polls"].([]interface{})
	if !okPolls || len(pollsList) == 0 {
		return
	}

	var currentViewerID int64
	if u != nil {
		currentViewerID = u.MaxViewerID
	}

	for _, pItem := range pollsList {
		pMap, ok := pItem.(map[string]interface{})
		if !ok {
			continue
		}

		pollID := parseMaxInt64(pMap["pollId"])
		if pollID == 0 {
			continue
		}

		var matchedItem *ActivePollItem
		activePolls.Range(func(key, value interface{}) bool {
			item := value.(ActivePollItem)
			if item.PollID == pollID {
				matchedItem = &item
				return false
			}
			return true
		})

		if matchedItem == nil {
			continue
		}

		qTitle := parseMaxString(pMap["title"])
		if qTitle == "" {
			qTitle = parseMaxString(pMap["question"])
		}

		answersList, _ := pMap["answers"].([]interface{})
		if len(answersList) == 0 {
			answersList, _ = pMap["options"].([]interface{})
		}

		stateMap, _ := pMap["state"].(map[string]interface{})

		newText := formatCanonicalPollText(qTitle, answersList, stateMap, currentViewerID)
		if newText == "" {
			continue
		}

		lastText, hasLastText := lastEditedTexts.Load(matchedItem.MessageID)
		if hasLastText && lastText == newText {
			continue
		}

		lastEditedTexts.Store(matchedItem.MessageID, newText)

		var targetRooms []id.RoomID
		if globalUserManager != nil {
			for _, u := range globalUserManager.GetAllUsers() {
				if rID := u.GetPortalRoom(matchedItem.ChatID); rID != "" {
					targetRooms = append(targetRooms, rID)
				}
			}
		}

		ghost := passiveGhost(ctx, matchedItem.SenderID)
		if ghost == nil {
			ghost = as.BotIntent()
		}

		for _, pRoomID := range targetRooms {
			existingEvtID := getEventIDForMaxMsgID(matchedItem.MessageID, pRoomID)
			if existingEvtID == "" {
				existingEvtID = matchedItem.EventID
			}
			if existingEvtID != "" && pRoomID != "" {
				editEvtID := sendGhostE2EEEdit(ctx, pRoomID, existingEvtID, newText, ghost, time.Now().UnixMilli())
				log.Printf("[Poll Live Update SUCCESS] Updated Matrix message %s (MsgID=%d, PollID=%d) in room %s -> EditEvtID=%s",
					existingEvtID, matchedItem.MessageID, matchedItem.PollID, pRoomID, editEvtID)
			}
		}
	}
}

// startPollSyncWorker polls active MAX polls every 12 seconds for updated vote counts.
func startPollSyncWorker(ctx context.Context) {
	loadActivePolls()
	ticker := time.NewTicker(12 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Println("[PollSyncWorker] Stopped.")
			return
		case <-ticker.C:
			pollsByChat := make(map[int64][]maxgo.PollQueryItem)
			now := time.Now()

			activePolls.Range(func(key, value interface{}) bool {
				item := value.(ActivePollItem)
				// Skip polls older than 30 days without updates.
				if now.Sub(item.LastSeen) > 30*24*time.Hour {
					activePolls.Delete(key)
					return true
				}
				pollsByChat[item.ChatID] = append(pollsByChat[item.ChatID], maxgo.PollQueryItem{
					PollID:    item.PollID,
					MessageID: item.MessageID,
				})
				return true
			})

			for chatID, pollItems := range pollsByChat {
				if len(pollItems) == 0 {
					continue
				}
				var chatClient *maxgo.Client
				if globalUserManager != nil {
					for _, usr := range globalUserManager.GetAllUsers() {
						if usr.GetPortalRoom(chatID) != "" && usr.MaxClient != nil && usr.MaxClient.IsConnected() {
							chatClient = usr.MaxClient
							break
						}
					}
				}
				if chatClient != nil {
					_ = chatClient.GetPollUpdates(chatID, pollItems)
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
	}
}

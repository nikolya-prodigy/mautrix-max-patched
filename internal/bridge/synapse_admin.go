package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func getSynapseAdminToken() string {
	if AppConfig.Sync.ManualPortals {
		return ""
	}
	if tok := os.Getenv("SYNAPSE_ADMIN_TOKEN"); tok != "" {
		return tok
	}
	if AppConfig.Homeserver.AdminToken != "" {
		return AppConfig.Homeserver.AdminToken
	}
	if as != nil && as.Registration != nil {
		return as.Registration.AppToken
	}
	return ""
}

func purgeRoomFromSynapse(ctx context.Context, roomID id.RoomID) {
	if roomID == "" {
		return
	}
	url := fmt.Sprintf("%s/_synapse/admin/v1/rooms/%s", resolveHomeserverURL(), roomID)
	payload := map[string]interface{}{
		"purge": true,
	}
	data, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, "DELETE", url, bytes.NewReader(data))
	if err != nil {
		log.Printf("[Purge Room Request Err] %s: %v", roomID, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	tok := getSynapseAdminToken()
	if tok == "" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		defer resp.Body.Close()
		respBytes, _ := io.ReadAll(resp.Body)
		log.Printf("[Purge Room Synapse] Room %s status %d: %s", roomID, resp.StatusCode, string(respBytes))
	} else {
		log.Printf("[Purge Room Error] Room %s: %v", roomID, err)
	}
}

func purgeMediaFromSynapse(ctx context.Context) {
	nowMs := time.Now().UnixNano() / 1e6
	url := fmt.Sprintf("%s/_matrix/client/v1/admin/media/purge_local_media?before_ts=%d", resolveHomeserverURL(), nowMs)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	tok := getSynapseAdminToken()
	if tok == "" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		defer resp.Body.Close()
		respBytes, _ := io.ReadAll(resp.Body)
		log.Printf("[Purge Media Synapse] status %d: %s", resp.StatusCode, string(respBytes))
	}
}

func cleanSinglePortalRoom(ctx context.Context, roomID id.RoomID, chatID int64, isPurge bool) {
	var userMXID id.UserID
	var u *User
	if globalDB != nil && roomID != "" {
		if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil {
			userMXID = p.ReceiverMXID
			if globalUserManager != nil {
				u = globalUserManager.GetUserByMXID(userMXID, false)
			}
			if chatID == 0 {
				chatID = p.ChatID
			}
		}
	}
	if u == nil {
		u = findUserByRoomID(roomID)
	}
	if u == nil && globalDB != nil {
		if portal, err := globalDB.GetPortalByRoomID(roomID); err == nil && portal != nil && portal.ReceiverMXID != "" {
			if globalUserManager != nil {
				u = globalUserManager.GetUserByMXID(id.UserID(portal.ReceiverMXID), false)
			}
		}
	}
	if userMXID == "" && u != nil {
		userMXID = u.MXID
	}
	log.Printf("[Clean Single Portal] Room %s (ChatID=%d, User=%s, Purge=%v)", roomID, chatID, userMXID, isPurge)

	if chatID != 0 && u != nil {
		u.mu.Lock()
		u.PortalRooms[chatID] = ""
		u.mu.Unlock()
		u.SavePortal(chatID)
	}
	DeleteRoomChatIDMapping(roomID)
	clearRoomMsgMappings(roomID)

	_ = as.BotIntent().EnsureJoined(ctx, roomID)
	_, _ = as.BotIntent().KickUser(ctx, roomID, &mautrix.ReqKickUser{UserID: userMXID, Reason: "Удаление портала"})
	_, _ = as.BotIntent().LeaveRoom(ctx, roomID)

	// Avoid immediate hard-purge so Matrix clients receive the leave state cleanly via sync.
}

func redactRoomMessages(ctx context.Context, roomID id.RoomID, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}

	fromToken := ""
	redactedCount := 0

	for redactedCount < limit {
		batchSize := 100
		if limit-redactedCount < batchSize {
			batchSize = limit - redactedCount
		}

		resp, err := as.BotIntent().Messages(ctx, roomID, fromToken, "", 'b', nil, batchSize)
		if err != nil {
			if redactedCount > 0 {
				return redactedCount, nil
			}
			return 0, err
		}
		if resp == nil || len(resp.Chunk) == 0 {
			break
		}

		var toRedact []id.EventID
		for _, ev := range resp.Chunk {
			if ev == nil {
				continue
			}
			if ev.Unsigned.RedactedBecause != nil {
				continue
			}
			if ev.Type == event.EventMessage || ev.Type == event.EventEncrypted || ev.Type.Type == "m.room.message" || ev.Type.Type == "m.room.encrypted" {
				toRedact = append(toRedact, ev.ID)
			}
		}

		if len(toRedact) > 0 {
			var wg sync.WaitGroup
			sem := make(chan struct{}, 15) // Limit concurrent Synapse redaction requests.
			for _, evID := range toRedact {
				if redactedCount >= limit {
					break
				}
				redactedCount++
				wg.Add(1)
				sem <- struct{}{}
				go func(eid id.EventID) {
					defer wg.Done()
					defer func() { <-sem }()
					_, _ = as.BotIntent().RedactEvent(ctx, roomID, eid, mautrix.ReqRedact{
						Reason: "Очистка комнаты",
					})
				}(evID)
			}
			wg.Wait()
		}

		if resp.End == "" || resp.End == fromToken {
			break
		}
		fromToken = resp.End
	}

	return redactedCount, nil
}

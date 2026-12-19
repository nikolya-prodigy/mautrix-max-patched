package bridge

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

type presenceEntry struct {
	status     int64     // 1 = Online, 2 = Offline
	seen       time.Time // Last seen timestamp
	lastUpdate time.Time
}

var ghostPresenceCache sync.Map // map[int64]*presenceEntry

func formatLastSeenTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	loc := time.Local
	now := time.Now().In(loc)
	seen := t.In(loc)

	nowYear, nowMonth, nowDay := now.Date()
	seenYear, seenMonth, seenDay := seen.Date()

	timeStr := seen.Format("15:04")

	if nowYear == seenYear && nowMonth == seenMonth && nowDay == seenDay {
		return fmt.Sprintf("сегодня в %s", timeStr)
	}

	yesterday := now.AddDate(0, 0, -1)
	yYear, yMonth, yDay := yesterday.Date()
	if yYear == seenYear && yMonth == seenMonth && yDay == seenDay {
		return fmt.Sprintf("вчера в %s", timeStr)
	}

	monthsRu := [...]string{
		"", "января", "февраля", "марта", "апреля", "мая", "июня",
		"июля", "августа", "сентября", "октября", "ноября", "декабря",
	}
	monthName := monthsRu[seenMonth]
	if monthName == "" {
		monthName = seen.Format("Jan")
	}

	if nowYear == seenYear {
		return fmt.Sprintf("%d %s в %s", seenDay, monthName, timeStr)
	}
	return fmt.Sprintf("%d %s %d в %s", seenDay, monthName, seenYear, timeStr)
}

func getContactOnlineStatus(targetUID int64) (isOnline bool, lastSeenStr string, hasData bool) {
	var entry *presenceEntry
	val, ok := ghostPresenceCache.Load(targetUID)
	if ok && val != nil {
		entry, _ = val.(*presenceEntry)
	}
	if entry == nil && globalDB != nil {
		status, seen, updatedAt, err := globalDB.GetContactPresence(targetUID)
		if err == nil && (status != 0 || !seen.IsZero() || !updatedAt.IsZero()) {
			entry = &presenceEntry{
				status:     status,
				seen:       seen,
				lastUpdate: updatedAt,
			}
			ghostPresenceCache.Store(targetUID, entry)
		}
	}
	if entry == nil {
		return false, "", false
	}
	// Consider status=1 online for up to 5 minutes since last confirmed activity.
	if entry.status == 1 {
		if !entry.lastUpdate.IsZero() && time.Since(entry.lastUpdate) > 5*time.Minute {
			if !entry.seen.IsZero() {
				return false, formatLastSeenTime(entry.seen), true
			}
			return false, "", true
		}
		return true, "", true
	}
	if !entry.seen.IsZero() {
		return false, formatLastSeenTime(entry.seen), true
	}
	return false, "", true
}

func formatOnlineStatusMessage(targetUID int64, contactTitle string, isDirectChat bool) string {
	isOnline, lastSeen, _ := getContactOnlineStatus(targetUID)

	var statusPart string
	if isOnline {
		statusPart = "🟢 В сети"
	} else if lastSeen != "" {
		statusPart = fmt.Sprintf("🔴 Не в сети. Был(а): %s", lastSeen)
	} else {
		statusPart = "🔴 Не в сети"
	}

	if isDirectChat || contactTitle == "" {
		return statusPart
	}
	return fmt.Sprintf("%s: %s", contactTitle, statusPart)
}

// isDirectContactUser reports whether targetUID is the peer of an active 1-on-1 dialog for u.
func isDirectContactUser(u *User, targetUID int64) bool {
	if targetUID <= 0 || u == nil {
		return false
	}
	var directChatID int64
	u.ChatToUserID.Range(func(key, val interface{}) bool {
		if uid, ok := val.(int64); ok && uid == targetUID {
			if cid, okCid := key.(int64); okCid {
				directChatID = cid
				return false
			}
		}
		return true
	})
	if directChatID != 0 && !isSavedMessagesChatIDForUser(u, directChatID) && !isMaxSystemBotChatIDForUser(u, directChatID) {
		u.mu.RLock()
		rID := u.PortalRooms[directChatID]
		u.mu.RUnlock()
		if rID != "" {
			return true
		}
	}
	// Check MAX XOR dialog ID formula: ChatID = ViewerID ^ TargetUID.
	if u.MaxViewerID != 0 {
		xorChatID := u.MaxViewerID ^ targetUID
		if xorChatID != 0 && !isSavedMessagesChatIDForUser(u, xorChatID) && !isMaxSystemBotChatIDForUser(u, xorChatID) {
			u.mu.RLock()
			rID := u.PortalRooms[xorChatID]
			cType := u.PortalChatTypes[xorChatID]
			u.mu.RUnlock()
			if rID != "" && (cType == "DIALOG" || cType == "") {
				return true
			}
		}
	}
	if globalDB != nil {
		allPortals, err := globalDB.GetAllPortals()
		if err == nil {
			for _, p := range allPortals {
				if p == nil || p.RoomID == "" || p.ChatType != "DIALOG" || p.ChatID <= 0 {
					continue
				}
				if isSavedMessagesChatIDForUser(u, p.ChatID) || isMaxSystemBotChatIDForUser(u, p.ChatID) {
					continue
				}
				if p.ChatID == targetUID || (u.MaxViewerID != 0 && p.ChatID == (u.MaxViewerID^targetUID)) {
					return true
				}
			}
		}
	}
	return false
}

// isAnyUserDirectContact reports whether targetUID belongs to any active user's 1-on-1 dialog.
func isAnyUserDirectContact(targetUID int64) bool {
	if targetUID <= 0 {
		return false
	}
	if globalUserManager != nil {
		globalUserManager.mu.RLock()
		defer globalUserManager.mu.RUnlock()
		for _, u := range globalUserManager.users {
			if u != nil && isDirectContactUser(u, targetUID) {
				return true
			}
		}
	}
	if globalDB != nil {
		allPortals, err := globalDB.GetAllPortals()
		if err == nil {
			for _, p := range allPortals {
				if p == nil || p.RoomID == "" || p.ChatType != "DIALOG" || p.ChatID <= 0 {
					continue
				}
				if p.ChatID == targetUID {
					return true
				}
			}
		}
	}
	return false
}

// recordContactActivity refreshes a contact's online presence on incoming messages, typing, or reactions.
func recordContactActivity(targetUID int64) {
	if targetUID <= 0 || (AppConfig.Sync.useLazyGhosts() && cachedGhost(targetUID) == nil) {
		return
	}
	now := time.Now()
	ghostPresenceCache.Store(targetUID, &presenceEntry{
		status:     1, // Online
		seen:       now,
		lastUpdate: now,
	})
	if globalDB != nil {
		_ = globalDB.SaveContactPresence(targetUID, 1, now, now)
	}

	go func(uid int64) {
		pCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ghost := passiveGhost(pCtx, uid)
		if ghost != nil && ghost.Client != nil {
			_ = ghost.Client.SetPresence(pCtx, mautrix.ReqPresence{
				Presence:  event.PresenceOnline,
				StatusMsg: "В сети",
			})
		}
	}(targetUID)
}

// handleOpcodePresence handles MAX online/offline push notifications (Opcode 132).
// It relays presence to Matrix via ghost.Client.SetPresence and focuses the chat (Opcode 49)
// when a peer comes online to subscribe to typing indicators.
func handleOpcodePresence(ctx context.Context, u *User, pkt *maxgo.Packet) {
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}
	userID := parseMaxInt64(payloadMap["userId"])
	if userID == 0 {
		return
	}

	myViewerID := int64(0)
	if u != nil && u.MaxViewerID != 0 {
		myViewerID = u.MaxViewerID
	}
	// Do not relay presence for the account owner (managed by their Matrix client).
	if myViewerID != 0 && userID == myViewerID {
		return
	}

	// Only relay presence for peers of active 1-on-1 dialogs.
	if !isAnyUserDirectContact(userID) {
		return
	}

	presenceMap, _ := payloadMap["presence"].(map[string]interface{})
	status := parseMaxInt64(presenceMap["status"]) // 1 = Online, 2 = Offline
	seenTs := parseMaxInt64(presenceMap["seen"])
	var seenTime time.Time
	if seenTs > 0 {
		if seenTs > 1e11 {
			seenTime = time.UnixMilli(seenTs)
		} else {
			seenTime = time.Unix(seenTs, 0)
		}
	}
	if status == 0 && seenTs > 0 {
		status = 2 // Offline
	}
	if status != 1 && status != 2 {
		return
	}

	// Debounce repeated identical presence states for 30s; transmit state transitions immediately.
	now := time.Now()
	if val, ok := ghostPresenceCache.Load(userID); ok {
		entry := val.(*presenceEntry)
		if entry.status == status && now.Sub(entry.lastUpdate) < 30*time.Second {
			if !seenTime.IsZero() {
				entry.seen = seenTime
				if globalDB != nil {
					_ = globalDB.SaveContactPresence(userID, status, seenTime, now)
				}
			}
			return
		}
	}
	ghostPresenceCache.Store(userID, &presenceEntry{
		status:     status,
		seen:       seenTime,
		lastUpdate: now,
	})
	if globalDB != nil {
		_ = globalDB.SaveContactPresence(userID, status, seenTime, now)
	}

	// Update Matrix presence asynchronously via the contact's ghost user.
	go func(targetUID int64, targetStatus int64, targetSeen time.Time) {
		pCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		ghost := passiveGhost(pCtx, targetUID)
		if ghost == nil || ghost.Client == nil {
			log.Printf("[Ghost Presence Error] Cannot get ghost intent for UserID=%d (ghost is nil)", targetUID)
			return
		}

		matrixPresence := event.PresenceOffline
		statusMsg := ""
		if targetStatus == 1 {
			matrixPresence = event.PresenceOnline
			statusMsg = "В сети"
		} else if !targetSeen.IsZero() {
			statusMsg = "Был(а): " + formatLastSeenTime(targetSeen)
		}

		err := ghost.Client.SetPresence(pCtx, mautrix.ReqPresence{
			Presence:  matrixPresence,
			StatusMsg: statusMsg,
		})
		if err != nil {
			log.Printf("[Ghost Presence] Failed to set presence %s for user %d: %v", matrixPresence, targetUID, err)
		} else {
			log.Printf("[Ghost Presence] Set presence %s (%s) for user %d (%s)", matrixPresence, statusMsg, targetUID, ghost.UserID)
		}
	}(userID, status, seenTime)

	// Focus the chat (Opcode 49) when the peer comes online to receive typing events.
	if status == 1 {
		var targetChatID int64
		if u != nil {
			u.ChatToUserID.Range(func(key, value interface{}) bool {
				if uid, ok := value.(int64); ok && uid == userID {
					if cid, ok := key.(int64); ok {
						targetChatID = cid
						return false
					}
				}
				return true
			})
			if targetChatID == 0 && u.MaxViewerID != 0 {
				targetChatID = u.MaxViewerID ^ userID
			}
		}
		if targetChatID == 0 {
			chatToUserID.Range(func(key, value interface{}) bool {
				if uid, ok := value.(int64); ok && uid == userID {
					if cid, ok := key.(int64); ok {
						targetChatID = cid
						return false
					}
				}
				return true
			})
		}
		var client *maxgo.Client
		if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
			client = u.MaxClient
		}
		if targetChatID != 0 && client != nil && client.IsConnected() {
			_ = client.FocusChat(targetChatID)
			log.Printf("[MAX FocusChat] Focused ChatID=%d on user %d online", targetChatID, userID)
		}
	}
}

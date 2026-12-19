package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

type PendingSearchResult struct {
	ContactID   int64
	ContactName string
	AvatarURL   string
	Phone       string
	ReplyRoom   id.RoomID
	CreatedAt   time.Time
}

var (
	pendingSearchRoom    sync.Map // string(MXID) or "search" -> id.RoomID
	pendingSearchMu      sync.Mutex
	lastPendingSearch    *PendingSearchResult
	userPendingSearches  sync.Map // string(MXID) -> *PendingSearchResult
	pendingCreateDialogs sync.Map // CID (int64) -> *PendingSearchResult
	pendingUsersToDialog sync.Map // UserID (int64) -> *PendingSearchResult
)

func setUserPendingSearch(u *User, res *PendingSearchResult) {
	if u != nil && u.MXID != "" {
		userPendingSearches.Store(string(u.MXID), res)
	}
	if AppConfig.Sync.IsolateContacts {
		return
	}
	pendingSearchMu.Lock()
	lastPendingSearch = res
	pendingSearchMu.Unlock()
}

func getUserPendingSearch(u *User) *PendingSearchResult {
	if u != nil && u.MXID != "" {
		if val, ok := userPendingSearches.Load(string(u.MXID)); ok && val != nil {
			return val.(*PendingSearchResult)
		}
	}
	if AppConfig.Sync.IsolateContacts {
		return nil
	}
	pendingSearchMu.Lock()
	defer pendingSearchMu.Unlock()
	return lastPendingSearch
}

func clearUserPendingSearch(u *User) {
	if u != nil && u.MXID != "" {
		userPendingSearches.Delete(string(u.MXID))
	}
	if AppConfig.Sync.IsolateContacts {
		return
	}
	pendingSearchMu.Lock()
	lastPendingSearch = nil
	pendingSearchMu.Unlock()
}

// handleOpcodeSearchResult handles phone number lookup responses (Opcode 46).
func handleOpcodeSearchResult(ctx context.Context, u *User, pkt *maxgo.Packet) {
	var replyRoom id.RoomID
	if u != nil && u.MXID != "" {
		if rVal, ok := pendingSearchRoom.LoadAndDelete(string(u.MXID)); ok {
			replyRoom = rVal.(id.RoomID)
		} else {
			replyRoom = u.GetControlRoom()
		}
	}
	if replyRoom == "" && !AppConfig.Sync.IsolateContacts {
		if rVal, ok := pendingSearchRoom.LoadAndDelete("search"); ok {
			replyRoom = rVal.(id.RoomID)
		}
	}
	if replyRoom == "" {
		log.Printf("[Opcode 46 Search] No target room found for search response, dropping")
		return
	}

	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		payloadJSON, _ := json.Marshal(pkt.Payload)
		sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("Ответ на поиск (raw): <code>%s</code>", string(payloadJSON)))
		return
	}

	var contactID int64
	var contactName string
	var avatarURL string

	extractAvatarFromMap := func(m map[string]interface{}) string {
		if m == nil {
			return ""
		}
		for _, key := range []string{"baseRawUrl", "baseUrl", "baseIconUrl", "baseRawIconUrl", "avatarUrl", "iconUrl"} {
			if u, ok := m[key].(string); ok && u != "" {
				return u
			}
		}
		for _, subKey := range []string{"picture", "photo", "avatar"} {
			if sub, ok := m[subKey].(map[string]interface{}); ok {
				for _, key := range []string{"baseRawUrl", "baseUrl", "url", "baseIconUrl", "avatarUrl"} {
					if u, ok := sub[key].(string); ok && u != "" {
						return u
					}
				}
			}
		}
		return ""
	}

	if contact, ok := payloadMap["contact"].(map[string]interface{}); ok {
		contactID = parseMaxInt64(contact["id"])
		contactName = extractContactDisplayName(contact)
		avatarURL = extractAvatarFromMap(contact)
	} else if contacts, ok := payloadMap["contacts"].([]interface{}); ok && len(contacts) > 0 {
		if cMap, ok := contacts[0].(map[string]interface{}); ok {
			contactID = parseMaxInt64(cMap["id"])
			contactName = extractContactDisplayName(cMap)
			avatarURL = extractAvatarFromMap(cMap)
		}
	}

	if AppConfig.Sync.IsolateContacts {
		if avatarURL == "" {
			avatarURL = u.privateContact(contactID).avatarURL
		}
	} else if contactID != 0 && avatarURL == "" {
		if globalDB != nil {
			if _, dbAv, err := globalDB.GetContact(contactID); err == nil && dbAv != "" {
				avatarURL = dbAv
			}
		}
		if avatarURL == "" {
			if av, ok := ghostAvatars.Load(contactID); ok && av != nil {
				if avStr, okStr := av.(string); okStr && avStr != "" {
					avatarURL = avStr
				}
			}
		}
	}

	if contactID == 0 {
		sendEncryptedNotice(ctx, replyRoom, "Пользователь с таким номером телефона не найден в MAX.")
		return
	}

	if contactName == "" {
		contactName = fmt.Sprintf("Пользователь %d", contactID)
	}

	// Store pending confirmation state for dialog creation.
	pending := &PendingSearchResult{
		ContactID:   contactID,
		ContactName: contactName,
		AvatarURL:   avatarURL,
		ReplyRoom:   replyRoom,
		CreatedAt:   time.Now(),
	}
	setUserPendingSearch(u, pending)

	if AppConfig.Sync.IsolateContacts {
		u.rememberPrivateContact(contactID, contactName, avatarURL)
	} else {
		contactNames.Store(contactID, contactName)
		if avatarURL != "" {
			ghostAvatars.Store(contactID, avatarURL)
		}
		if globalDB != nil {
			_ = globalDB.SaveContact(contactID, contactName, avatarURL)
		}
	}
	if avatarURL != "" && u != nil && !AppConfig.Sync.IsolateContacts {
		u.mu.Lock()
		u.PortalAvatars[contactID] = avatarURL
		u.mu.Unlock()
		u.SavePortal(contactID)
	}

	msg := fmt.Sprintf("<b>Найден пользователь в MAX:</b><br/>"+
		"• <b>Имя:</b> %s<br/>", contactName)
	if avatarURL != "" {
		msg += fmt.Sprintf("• <b>Аватар:</b> <a href=\"%s\">Просмотр</a><br/>", avatarURL)
	}
	msg += "<br/>Создать комнату? Ответьте: <code>да</code> / <code>нет</code>"

	sendEncryptedNotice(ctx, replyRoom, msg)
	log.Printf("[Search Result] Found UserID=%d, awaiting confirmation", contactID)
}

package bridge

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/id"
)

type chatEntry struct {
	id       int64
	title    string
	roomID   id.RoomID
	chatType string
}

// Prefer the actual participant reported by MAX. XOR is a fallback for
// dialogs restored from storage or received without participants.
func (u *User) dialogPeer(cid, viewer int64) int64 {
	if cid <= 0 || cid == viewer {
		return 0
	}
	if cid == MaxSystemBotUserID {
		return MaxSystemBotUserID
	}
	if mapped, ok := u.ChatToUserID.Load(cid); ok {
		if uid, ok := mapped.(int64); ok && uid > 0 && uid != viewer {
			return uid
		}
	}
	if viewer > 0 {
		return viewer ^ cid
	}
	return 0
}

func missingChatTitle(title string) bool {
	title = strings.TrimSpace(title)
	if title == "" {
		return true
	}
	for _, prefix := range []string{"Пользователь ", "Диалог ", "Чат ", "User ", "Chat "} {
		if suffix, ok := strings.CutPrefix(title, prefix); ok {
			_, err := strconv.ParseUint(suffix, 10, 64)
			return err == nil
		}
	}
	return false
}

// Only an explicit chat list request may fetch names for unopened dialogs.
// Never enumerate group members or use another login's profile cache.
// Returns false if the session is no longer authorized.
func (u *User) resolveMissingChatTitles(ctx context.Context) bool {
	u.mu.RLock()
	viewer, client := u.MaxViewerID, u.MaxClient
	if !u.IsAuthed || viewer <= 0 {
		u.mu.RUnlock()
		return false
	}
	chats := make(map[int64][]int64)
	var missing []int64
	names := make(map[int64]string)
	for cid, title := range u.PortalTitles {
		kind := u.PortalChatTypes[cid]
		if (kind != "DIALOG" && kind != "BOT") || !missingChatTitle(title) {
			continue
		}
		uid := u.dialogPeer(cid, viewer)
		if uid <= 0 {
			continue
		}
		if _, seen := chats[uid]; !seen {
			if name := u.privateContact(uid).name; !missingChatTitle(name) {
				names[uid] = name
			} else if uid == MaxSystemBotUserID {
				names[uid] = MaxSystemBotTitle
			} else {
				missing = append(missing, uid)
			}
		}
		chats[uid] = append(chats[uid], cid)
	}
	u.mu.RUnlock()

	var profiles []any
	if len(missing) > 0 && client != nil && client.IsConnected() {
		lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for batch := range slices.Chunk(missing, 50) {
			contacts, err := client.LookupContacts(lookupCtx, batch)
			if err != nil {
				log.Printf("[Chat list WARN] Profile lookup failed (%T)", err)
				break
			}
			for _, contact := range contacts {
				uid := parseMaxInt64(contact["id"])
				if !slices.Contains(batch, uid) {
					continue
				}
				profiles = append(profiles, contact)
				if name := extractContactDisplayName(contact); !missingChatTitle(name) {
					names[uid] = name
				}
			}
		}
	}

	u.mu.Lock()
	if !u.IsAuthed || viewer != u.MaxViewerID || client != u.MaxClient {
		u.mu.Unlock()
		return false
	}
	for _, raw := range profiles {
		contact := raw.(map[string]any)
		u.rememberServiceContact(parseMaxInt64(contact["id"]), contact)
	}
	type titleUpdate struct {
		cid            int64
		previous, name string
	}
	var changed []titleUpdate
	for uid, name := range names {
		for _, cid := range chats[uid] {
			title, exists := u.PortalTitles[cid]
			kind := u.PortalChatTypes[cid]
			if exists && (kind == "DIALOG" || kind == "BOT") && missingChatTitle(title) && u.dialogPeer(cid, viewer) == uid {
				u.PortalTitles[cid] = name
				changed = append(changed, titleUpdate{cid, title, name})
			}
		}
	}
	u.mu.Unlock()
	u.recordContactRefs(profiles, 0)
	if u.DB != nil {
		for _, update := range changed {
			if err := u.DB.updatePortalTitle(update.cid, u.MXID, update.previous, update.name); err != nil {
				log.Printf("[Chat list WARN] Failed to save title (%T)", err)
			}
		}
	}
	return true
}

func getSortedChatEntries(u *User) (groups, direct, bots []chatEntry) {
	if u == nil {
		return
	}
	u.mu.RLock()
	viewerID := u.MaxViewerID
	portalTitles := make(map[int64]string, len(u.PortalTitles))
	for cid, title := range u.PortalTitles {
		portalTitles[cid] = title
	}
	portalRooms := make(map[int64]id.RoomID, len(u.PortalRooms))
	for cid, rid := range u.PortalRooms {
		if AppConfig.Sync.ManualPortals && u.PortalIgnored[cid] {
			continue
		}
		portalRooms[cid] = rid
	}
	portalTypes := make(map[int64]string, len(u.PortalChatTypes))
	for cid, ct := range u.PortalChatTypes {
		portalTypes[cid] = ct
	}
	u.mu.RUnlock()

	for cid, title := range portalTitles {
		if isSavedMessagesChatIDForUser(u, cid) {
			title = SavedMessagesTitle
		} else {
			partnerID := u.dialogPeer(cid, viewerID)

			if AppConfig.Sync.IsolateContacts {
				if info := u.privateContact(partnerID); !missingChatTitle(info.name) {
					title = info.name
				}
			} else if partnerID != 0 {
				if cName, ok := contactNames.Load(partnerID); ok && cName.(string) != "" {
					title = cName.(string)
				} else if globalDB != nil {
					if name, _, err := globalDB.GetContact(partnerID); err == nil && name != "" {
						title = name
						contactNames.Store(partnerID, title)
					}
				}
			}

			if title == "" {
				if name, ok := getKnownContactTitleForUser(u, cid); ok && name != "" {
					title = name
				}
			}

			if title == "" && cid > 0 {
				if partnerID != 0 {
					title = fmt.Sprintf("Пользователь %d", partnerID)
				} else {
					title = fmt.Sprintf("Диалог %d", cid)
				}
			}
		}

		if title == "" {
			if cid < 0 {
				title = fmt.Sprintf("Группа %d", -cid)
			} else {
				title = fmt.Sprintf("Чат %d", cid)
			}
		}

		roomID := portalRooms[cid]
		cType := portalTypes[cid]
		entry := chatEntry{id: cid, title: title, roomID: roomID, chatType: cType}

		if cType == "BOT" || isMaxSystemBotChatIDForUser(u, cid) {
			bots = append(bots, entry)
		} else if cid < 0 || cType == "GROUP" {
			groups = append(groups, entry)
		} else {
			direct = append(direct, entry)
		}
	}

	sortChats := func(list []chatEntry) {
		sort.Slice(list, func(i, j int) bool {
			if isSavedMessagesChatIDForUser(u, list[i].id) {
				return true
			}
			if isSavedMessagesChatIDForUser(u, list[j].id) {
				return false
			}
			if list[i].title == list[j].title {
				return list[i].id < list[j].id
			}
			return list[i].title < list[j].title
		})
	}
	sortChats(groups)
	sortChats(direct)
	sortChats(bots)
	return groups, direct, bots
}

func getChatByListIndex(u *User, idx int) int64 {
	if u != nil {
		return u.GetChatByListIndex(idx)
	}
	return 0
}

func parseChatTargets(u *User, arg string) []int64 {
	arg = strings.TrimSpace(arg)
	arg = strings.Trim(arg, "\"'`")
	if arg == "" || u == nil {
		return nil
	}

	var targets []int64
	seen := make(map[int64]bool)

	addID := func(idVal int64) {
		if idVal != 0 && !seen[idVal] {
			seen[idVal] = true
			targets = append(targets, idVal)
		}
	}

	// Ranges like "1-5" or "1 - 5" (do not hold u.mu to avoid recursive locking in RebuildChatListIndex).
	if strings.Contains(arg, "-") && !strings.HasPrefix(arg, "-") {
		parts := strings.SplitN(arg, "-", 2)
		startStr := strings.TrimSpace(parts[0])
		endStr := strings.TrimSpace(parts[1])
		start, err1 := strconv.Atoi(startStr)
		end, err2 := strconv.Atoi(endStr)
		if err1 == nil && err2 == nil && start > 0 && end >= start {
			for i := start; i <= end; i++ {
				if cid := getChatByListIndex(u, i); cid != 0 {
					addID(cid)
				}
			}
			if len(targets) > 0 {
				return targets
			}
		}
	}

	// Comma- or space-separated index lists (e.g. "1, 3, 5").
	normalized := strings.ReplaceAll(arg, ",", " ")
	tokens := strings.Fields(normalized)
	allTokensNumeric := len(tokens) > 0
	for _, tok := range tokens {
		if _, err := strconv.Atoi(tok); err != nil {
			allTokensNumeric = false
			break
		}
	}

	if allTokensNumeric {
		for _, tok := range tokens {
			num, _ := strconv.Atoi(tok)
			if cid := getChatByListIndex(u, num); cid != 0 {
				addID(cid)
			}
		}
		if len(targets) > 0 {
			return targets
		}
	}

	u.mu.RLock()
	defer u.mu.RUnlock()

	// Direct numeric ChatID (positive or negative).
	if cid, err := strconv.ParseInt(arg, 10, 64); err == nil {
		if _, exists := u.PortalTitles[cid]; exists {
			addID(cid)
			return targets
		}
		if _, exists := u.PortalTitles[-cid]; exists && !AppConfig.Sync.ManualPortals {
			addID(-cid)
			return targets
		}
	}

	// 4. Matrix RoomID (!xxx)
	if strings.HasPrefix(arg, "!") {
		rid := id.RoomID(arg)
		if cid := GetChatIDForRoom(rid); cid != 0 {
			addID(cid)
			return targets
		}
		for cid, r := range u.PortalRooms {
			if r == rid {
				addID(cid)
				return targets
			}
		}
	}

	// Case-insensitive title substring match.
	argLower := strings.ToLower(arg)
	for cid, title := range u.PortalTitles {
		if strings.ToLower(title) == argLower {
			addID(cid)
			return targets
		}
	}
	for cid, title := range u.PortalTitles {
		if strings.Contains(strings.ToLower(title), argLower) {
			addID(cid)
		}
	}

	return targets
}

// splitArgsRespectingQuotes splits s into tokens while preserving single- and double-quoted substrings.
func splitArgsRespectingQuotes(s string) []string {
	var args []string
	var current strings.Builder
	inQuotes := false
	quoteChar := rune(0)

	for _, r := range s {
		if inQuotes {
			if r == quoteChar {
				inQuotes = false
			} else {
				current.WriteRune(r)
			}
		} else {
			if r == '"' || r == '\'' {
				inQuotes = true
				quoteChar = r
			} else if r == ' ' || r == '\t' {
				if current.Len() > 0 {
					args = append(args, current.String())
					current.Reset()
				}
			} else {
				current.WriteRune(r)
			}
		}
	}
	if current.Len() > 0 {
		args = append(args, current.String())
	}
	return args
}

// rememberUnbridgedChat makes a new chat selectable without importing its
// messages or looking up members. A packet may contain only a chat ID.
func (u *User) rememberUnbridgedChat(chatID int64) {
	if chatID == 0 {
		return
	}
	u.mu.Lock()
	if _, known := u.PortalTitles[chatID]; known || u.PortalIgnored[chatID] {
		u.mu.Unlock()
		return
	}
	u.PortalTitles[chatID] = ""
	if u.PortalChatTypes[chatID] == "" {
		if chatID < 0 {
			u.PortalChatTypes[chatID] = "GROUP"
		} else {
			u.PortalChatTypes[chatID] = "DIALOG"
		}
	}
	u.mu.Unlock()
	u.SavePortal(chatID)
}

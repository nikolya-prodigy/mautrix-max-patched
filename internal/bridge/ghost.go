package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/papaklim/mautrix-max/internal/cache"
	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

const (
	unresolvedContactTTL = 5 * time.Minute
	relayedMarkerKey     = "net.mautrix.max.relayed"
)

func withRelayedMarker(content interface{}) map[string]interface{} {
	if content == nil {
		return map[string]interface{}{relayedMarkerKey: true}
	}
	if m, ok := content.(map[string]interface{}); ok {
		cloned := make(map[string]interface{}, len(m)+1)
		for k, v := range m {
			cloned[k] = v
		}
		cloned[relayedMarkerKey] = true
		return cloned
	}
	if raw, err := json.Marshal(content); err == nil {
		var m map[string]interface{}
		if jsonErr := json.Unmarshal(raw, &m); jsonErr == nil && m != nil {
			m[relayedMarkerKey] = true
			return m
		}
	}
	return map[string]interface{}{relayedMarkerKey: true}
}

func sendEventWithRelayedMarker(ctx context.Context, intent *appservice.IntentAPI, roomID id.RoomID, evtType event.Type, content interface{}, ts int64) (*mautrix.RespSendEvent, error) {
	payload := withRelayedMarker(content)
	addRelayAuthor(ctx, evtType, payload)
	if AppConfig.Bridge.Encryption.Require {
		return sendRequiredAs(ctx, intent, roomID, evtType, payload, ts)
	}
	if ts != 0 {
		return intent.SendMassagedMessageEvent(ctx, roomID, evtType, payload, ts)
	}
	return intent.SendMessageEvent(ctx, roomID, evtType, payload)
}

// ghostIntents caches chatID -> *appservice.IntentAPI.
var ghostIntents sync.Map
var ghostDisplayNames sync.Map
var ghostAvatars sync.Map
var ghostAvatarMXCs sync.Map
var ghostRoomMembership = cache.NewTTLCache[string, bool](50000, 24*time.Hour)
var unresolvedContacts = cache.NewTTLCache[int64, time.Time](10000, unresolvedContactTTL)

type contactFlight struct {
	done      chan struct{}
	name      string
	avatarURL string
}

var (
	contactFlightMu sync.Mutex
	contactFlights  = make(map[int64]*contactFlight)
)

type contactResolvedInfo struct {
	name      string
	avatarURL string
}

func extractContactAvatarURL(cMap map[string]interface{}) string {
	for _, key := range []string{"baseRawUrl", "baseUrl", "baseIconUrl", "iconUrl", "avatarUrl"} {
		if u, ok := cMap[key].(string); ok && u != "" {
			return u
		}
	}
	return ""
}

func cacheResolvedContact(uid int64, name, avatarURL string) {
	if uid <= 0 {
		return
	}
	cleanName := strings.TrimSpace(name)
	if strings.HasPrefix(cleanName, "Пользователь ") {
		cleanName = ""
	}
	if cleanName != "" {
		contactNames.Store(uid, cleanName)
		if globalDB != nil {
			_ = globalDB.SaveContact(uid, cleanName, avatarURL)
		}
	}
	if avatarURL != "" {
		ghostAvatars.Store(uid, avatarURL)
	}
	if cleanName != "" || avatarURL != "" {
		unresolvedContacts.Delete(uid)
	}
}

func lookupCachedOrDBContact(uid int64) (string, string) {
	if AppConfig.Sync.IsolateContacts {
		return "", ""
	}
	if uid <= 0 {
		return "", ""
	}
	var realName, avatarURL string
	if nameVal, ok := contactNames.Load(uid); ok {
		if n, okStr := nameVal.(string); okStr && n != "" && !strings.HasPrefix(n, "Пользователь ") {
			realName = n
		}
	}
	if avVal, ok := ghostAvatars.Load(uid); ok {
		if av, okStr := avVal.(string); okStr && av != "" {
			avatarURL = av
		}
	}
	if realName != "" {
		return realName, avatarURL
	}
	if globalDB != nil {
		dbName, dbAv, err := globalDB.GetContact(uid)
		if err == nil {
			if dbName != "" && !strings.HasPrefix(dbName, "Пользователь ") {
				realName = dbName
				contactNames.Store(uid, realName)
			}
			if avatarURL == "" && dbAv != "" {
				avatarURL = dbAv
				ghostAvatars.Store(uid, avatarURL)
			}
		}
	}
	return realName, avatarURL
}

func storeContactMapFields(cMap map[string]interface{}) (int64, contactResolvedInfo) {
	cID := parseMaxInt64(cMap["id"])
	if cID == 0 {
		return 0, contactResolvedInfo{}
	}
	displayName := extractContactDisplayName(cMap)
	avatarURL := extractContactAvatarURL(cMap)
	cacheResolvedContact(cID, displayName, avatarURL)
	if strings.HasPrefix(displayName, "Пользователь ") {
		displayName = ""
	}
	return cID, contactResolvedInfo{name: displayName, avatarURL: avatarURL}
}

func selectContactClient(u *User) *maxgo.Client {
	if AppConfig.Sync.IsolateContacts && (u == nil || u.MaxClient == nil || !u.MaxClient.IsConnected()) {
		return nil
	}
	if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
		return u.MaxClient
	}
	return getAnyOnlineClient()
}

// resolveContactProfile resolves a contact profile using any available online client.
func resolveContactProfile(ctx context.Context, targetID int64) (string, string) {
	return resolveContactProfileForUser(ctx, nil, targetID)
}

// resolveContactProfileForUser resolves a contact profile via memory -> DB -> negative cache -> singleflight Opcode 32.
func resolveContactProfileForUser(ctx context.Context, u *User, targetID int64) (string, string) {
	if AppConfig.Sync.IsolateContacts {
		info := u.resolvePrivateContacts(ctx, []int64{targetID})[targetID]
		return info.name, info.avatarURL
	}
	if targetID <= 0 {
		return "", ""
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Check in-memory cache and local database.
	realName, avatarURL := lookupCachedOrDBContact(targetID)
	if realName != "" {
		return realName, avatarURL
	}

	// Check negative cache to avoid repeated queries for unknown IDs.
	if ts, ok := unresolvedContacts.Load(targetID); ok && time.Since(ts) < unresolvedContactTTL {
		return "", avatarURL
	}

	// 4. Per-ID singleflight
	contactFlightMu.Lock()
	if existing := contactFlights[targetID]; existing != nil {
		contactFlightMu.Unlock()
		select {
		case <-existing.done:
			name, av := existing.name, existing.avatarURL
			if name == "" {
				name, av = lookupCachedOrDBContact(targetID)
			}
			return name, av
		case <-ctx.Done():
			return "", avatarURL
		}
	}
	flight := &contactFlight{done: make(chan struct{})}
	contactFlights[targetID] = flight
	contactFlightMu.Unlock()

	defer func() {
		contactFlightMu.Lock()
		delete(contactFlights, targetID)
		contactFlightMu.Unlock()
		close(flight.done)
	}()

	// Re-check cache after acquiring singleflight.
	if name, av := lookupCachedOrDBContact(targetID); name != "" {
		flight.name, flight.avatarURL = name, av
		return name, av
	}

	// Synchronous Opcode 32 profile lookup correlated by Seq.
	client := selectContactClient(u)
	if client != nil && client.IsConnected() {
		reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		contacts, err := client.GetContacts(reqCtx, []int64{targetID})
		cancel()
		if err == nil {
			for _, cMap := range contacts {
				cid, info := storeContactMapFields(cMap)
				if cid == targetID {
					if info.name != "" {
						realName = info.name
					}
					if info.avatarURL != "" {
						avatarURL = info.avatarURL
					}
				}
			}
			if realName == "" {
				realName, avatarURL = lookupCachedOrDBContact(targetID)
			}
			if realName == "" {
				unresolvedContacts.Store(targetID, time.Now())
			}
		}
	}

	flight.name = realName
	flight.avatarURL = avatarURL
	return realName, avatarURL
}

// resolveContactsBatchForUser resolves contact profiles in batches of 50 (one RTT per chunk).
func resolveContactsBatchForUser(ctx context.Context, u *User, ids []int64) map[int64]contactResolvedInfo {
	if AppConfig.Sync.IsolateContacts {
		return u.resolvePrivateContacts(ctx, ids)
	}
	result := make(map[int64]contactResolvedInfo, len(ids))
	if len(ids) == 0 {
		return result
	}
	if ctx == nil {
		ctx = context.Background()
	}

	seen := make(map[int64]bool, len(ids))
	var missing []int64
	for _, uid := range ids {
		if uid <= 0 || seen[uid] {
			continue
		}
		seen[uid] = true

		name, av := lookupCachedOrDBContact(uid)
		if name != "" {
			result[uid] = contactResolvedInfo{name: name, avatarURL: av}
			continue
		}
		if ts, ok := unresolvedContacts.Load(uid); ok && time.Since(ts) < unresolvedContactTTL {
			continue
		}
		missing = append(missing, uid)
	}

	if len(missing) == 0 {
		return result
	}

	client := selectContactClient(u)
	if client == nil || !client.IsConnected() {
		return result
	}

	for i := 0; i < len(missing); i += 50 {
		end := i + 50
		if end > len(missing) {
			end = len(missing)
		}
		chunk := missing[i:end]
		batchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		contacts, err := client.GetContacts(batchCtx, chunk)
		cancel()
		if err != nil {
			log.Printf("[Batch Contact Resolve WARN] GetContacts failed for %d IDs: %v", len(chunk), err)
			continue
		}
		for _, cMap := range contacts {
			cid, info := storeContactMapFields(cMap)
			if cid != 0 && (info.name != "" || info.avatarURL != "") {
				result[cid] = info
			}
		}
		for _, uid := range chunk {
			if info, ok := result[uid]; !ok || info.name == "" {
				name, av := lookupCachedOrDBContact(uid)
				if name != "" {
					result[uid] = contactResolvedInfo{name: name, avatarURL: av}
				} else {
					unresolvedContacts.Store(uid, time.Now())
				}
			}
		}
	}

	return result
}

// getGhostMXID returns the Matrix ghost MXID for chatID.
func getGhostMXID(chatID int64) id.UserID {
	return id.UserID(fmt.Sprintf("@max_%d:%s", chatID, as.HomeserverDomain))
}

func getChannelGhostMXID(chatID int64) id.UserID {
	absID := chatID
	if absID < 0 {
		absID = -absID
	}
	return id.UserID(fmt.Sprintf("@max_chan_%d:%s", absID, as.HomeserverDomain))
}

// parseGhostTargetID extracts the MAX user or channel ID from a ghost MXID.
// Regular users (@max_<id>:domain) return +id; channels (@max_chan_<id>:domain) return -id.
func parseGhostTargetID(mxid id.UserID) int64 {
	lp := mxid.Localpart()
	if strings.HasPrefix(lp, "max_chan_") {
		idVal := parseMaxInt64(strings.TrimPrefix(lp, "max_chan_"))
		if idVal > 0 {
			return -idVal
		}
	} else if strings.HasPrefix(lp, "max_") {
		return parseMaxInt64(strings.TrimPrefix(lp, "max_"))
	}
	return 0
}

// prepareGhostProfile ensures the ghost has display name and avatar set before joining any Matrix room.
func prepareGhostProfile(ctx context.Context, ghost *appservice.IntentAPI, targetID int64) {
	if ghost == nil || targetID == 0 {
		return
	}

	pCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := ghost.EnsureRegistered(pCtx); err != nil {
		log.Printf("[Ghost Profile] EnsureRegistered failed for %s: %v", ghost.UserID, err)
	}

	// Shared profiles must not inherit a receiver's address book.
	if AppConfig.Sync.IsolateContacts {
		label := fmt.Sprintf("MAX %d", targetID)
		if current, ok := ghostDisplayNames.Load(targetID); !ok || current != label {
			if err := ghost.SetDisplayName(pCtx, label); err == nil {
				ghostDisplayNames.Store(targetID, label)
			}
		}
		return
	}

	// Regular user contact (targetID > 0).
	if targetID > 0 {
		realName, avatarURL := resolveContactProfile(pCtx, targetID)

		var avatarMXC string
		if mxcVal, ok := ghostAvatarMXCs.Load(targetID); ok && mxcVal.(string) != "" {
			avatarMXC = mxcVal.(string)
		} else if globalDB != nil {
			dbMXC, _ := globalDB.GetContactAvatarMXC(targetID)
			if dbMXC != "" {
				avatarMXC = dbMXC
				ghostAvatarMXCs.Store(targetID, avatarMXC)
			}
		}

		// Set display name before joining; cache only on success.
		if realName != "" {
			formattedName := realName
			if AppConfig.Bridge.DisplayNameSuffix != "" {
				formattedName = fmt.Sprintf("%s %s", realName, AppConfig.Bridge.DisplayNameSuffix)
			}
			if oldName, loaded := ghostDisplayNames.Load(targetID); !loaded || oldName.(string) != formattedName {
				if err := ghost.SetDisplayName(pCtx, formattedName); err != nil {
					ghostDisplayNames.Delete(targetID)
					log.Printf("[Ghost Profile] SetDisplayName '%s' for %s: %v", formattedName, ghost.UserID, err)
				} else {
					ghostDisplayNames.Store(targetID, formattedName)
					log.Printf("[Ghost Profile] Pre-configured display name '%s' for %s before join", formattedName, ghost.UserID)
				}
			}
		}

		// Set avatar URL before joining.
		if avatarMXC != "" {
			curAv, _ := ghost.GetOwnAvatarURL(pCtx)
			if string(curAv.CUString()) != avatarMXC {
				parsed, err := id.ParseContentURI(avatarMXC)
				if err == nil {
					_ = ghost.SetAvatarURL(pCtx, parsed)
					log.Printf("[Ghost Profile] Pre-configured avatar from MXC %s for %s before join", avatarMXC, ghost.UserID)
				}
			}
		} else if avatarURL != "" && (strings.HasPrefix(avatarURL, "http://") || strings.HasPrefix(avatarURL, "https://")) {
			uploadCtx, uploadCancel := context.WithTimeout(pCtx, 5*time.Second)
			resp, err := ghost.UploadLink(uploadCtx, avatarURL)
			uploadCancel()
			if err == nil && resp != nil && resp.ContentURI.CUString() != "" {
				mxcStr := string(resp.ContentURI.CUString())
				ghostAvatarMXCs.Store(targetID, mxcStr)
				if globalDB != nil {
					_ = globalDB.SaveContactFull(targetID, realName, avatarURL, mxcStr)
				}
				_ = ghost.SetAvatarURL(pCtx, resp.ContentURI)
				log.Printf("[Ghost Profile] Uploaded and pre-configured avatar %s for %s before join", mxcStr, ghost.UserID)
			}
		}
		return
	}

	// Channel or group ghost (targetID < 0).
	if targetID < 0 {
		chanTitle := getContactTitle(targetID)
		if chanTitle != "" {
			if oldName, loaded := ghostDisplayNames.Load(targetID); !loaded || oldName.(string) != chanTitle {
				if err := ghost.SetDisplayName(pCtx, chanTitle); err != nil {
					ghostDisplayNames.Delete(targetID)
					log.Printf("[Ghost Profile] SetDisplayName '%s' for channel %s: %v", chanTitle, ghost.UserID, err)
				} else {
					ghostDisplayNames.Store(targetID, chanTitle)
					log.Printf("[Ghost Profile] Pre-configured channel ghost %s with displayName='%s' before join", ghost.UserID, chanTitle)
				}
			}
		}

		var chanAvatar string
		if avVal, ok := ghostAvatars.Load(targetID); ok {
			chanAvatar = avVal.(string)
		} else if globalUserManager != nil {
			for _, u := range globalUserManager.GetAllUsers() {
				if av := u.GetPortalAvatar(targetID); av != "" {
					chanAvatar = av
					break
				}
				if av := u.GetPortalAvatar(-targetID); av != "" {
					chanAvatar = av
					break
				}
			}
		}
		if chanAvatar != "" {
			if strings.HasPrefix(chanAvatar, "mxc://") {
				parsed, err := id.ParseContentURI(chanAvatar)
				if err == nil {
					_ = ghost.SetAvatarURL(pCtx, parsed)
					ghostAvatarMXCs.Store(targetID, chanAvatar)
				}
			} else if strings.HasPrefix(chanAvatar, "http://") || strings.HasPrefix(chanAvatar, "https://") {
				if cachedMXCVal, ok := ghostAvatarMXCs.Load(targetID); ok && cachedMXCVal.(string) != "" {
					parsed, err := id.ParseContentURI(cachedMXCVal.(string))
					if err == nil {
						_ = ghost.SetAvatarURL(pCtx, parsed)
					}
				} else {
					uploadCtx, uploadCancel := context.WithTimeout(pCtx, 5*time.Second)
					resp, err := ghost.UploadLink(uploadCtx, chanAvatar)
					uploadCancel()
					if err == nil && resp != nil && resp.ContentURI.CUString() != "" {
						mxcStr := string(resp.ContentURI.CUString())
						ghostAvatarMXCs.Store(targetID, mxcStr)
						_ = ghost.SetAvatarURL(pCtx, resp.ContentURI)
					}
				}
			}
		}
	}
}

// getChannelGhostIntent returns the ghost intent for a channel or group.
func getChannelGhostIntent(ctx context.Context, chatID int64, title, avatarURL string) *appservice.IntentAPI {
	if chatID >= 0 {
		return nil
	}
	if cached, ok := ghostIntents.Load(chatID); ok {
		intent := cached.(*appservice.IntentAPI)
		if _, okName := ghostDisplayNames.Load(chatID); !okName {
			prepareGhostProfile(ctx, intent, chatID)
		}
		return intent
	}

	ghostMXID := getChannelGhostMXID(chatID)
	intent := as.Intent(ghostMXID)

	if err := intent.EnsureRegistered(ctx); err != nil {
		log.Printf("[Channel Ghost] EnsureRegistered for %s failed: %v", ghostMXID, err)
	}

	if title != "" && !AppConfig.Sync.IsolateContacts {
		ghostDisplayNames.Store(chatID, title)
		_ = intent.SetDisplayName(ctx, title)
	}
	if avatarURL != "" && !AppConfig.Sync.IsolateContacts {
		ghostAvatars.Store(chatID, avatarURL)
	}

	prepareGhostProfile(ctx, intent, chatID)

	ghostIntents.Store(chatID, intent)
	return intent
}

// Background updates must not provision Matrix identities in lazy mode.
// After a restart a ghost becomes active again when it sends a message.
func passiveGhost(ctx context.Context, uid int64) *appservice.IntentAPI {
	if !AppConfig.Sync.useLazyGhosts() {
		return getGhostIntent(ctx, uid)
	}
	return cachedGhost(uid)
}

func cachedGhost(uid int64) *appservice.IntentAPI {
	intent, _ := ghostIntents.Load(uid)
	ghost, _ := intent.(*appservice.IntentAPI)
	return ghost
}

// A reaction or receipt should not bring a ghost from a different portal into this one.
func passiveRoomGhost(ctx context.Context, uid int64, roomID id.RoomID) *appservice.IntentAPI {
	ghost := passiveGhost(ctx, uid)
	if ghost != nil && AppConfig.Sync.useLazyGhosts() && !isUserInRoom(ctx, ghost.UserID, roomID) {
		return nil
	}
	return ghost
}

// getGhostIntent returns (and registers if needed) the ghost intent for chatID.
// For channels and groups (chatID < 0), it uses the channel ghost with its title and avatar.
func getGhostIntent(ctx context.Context, chatID int64) *appservice.IntentAPI {
	if as == nil {
		return nil
	}
	// Special system chats.
	if chatID == 0 || isMaxSystemBotChatIDForUser(nil, chatID) {
		return nil
	}
	if chatID < 0 {
		return getChannelGhostIntent(ctx, chatID, "", "")
	}

	if cached, ok := ghostIntents.Load(chatID); ok {
		intent := cached.(*appservice.IntentAPI)
		if _, okName := ghostDisplayNames.Load(chatID); !okName {
			prepareGhostProfile(ctx, intent, chatID)
		}
		return intent
	}

	ghostMXID := getGhostMXID(chatID)
	intent := as.Intent(ghostMXID)

	if err := intent.EnsureRegistered(ctx); err != nil {
		log.Printf("[Ghost] EnsureRegistered for %s failed: %v", ghostMXID, err)
	}

	prepareGhostProfile(ctx, intent, chatID)

	ghostIntents.Store(chatID, intent)
	return intent
}

// syncGhostProfile updates a ghost's display name and unbadged avatar.
func syncGhostProfile(ctx context.Context, ghost *appservice.IntentAPI, targetID int64, displayName, avatarURL string) {
	if AppConfig.Sync.IsolateContacts {
		return
	}
	if ghost == nil {
		return
	}
	sCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	formattedName := displayName
	if AppConfig.Bridge.DisplayNameSuffix != "" && displayName != "" {
		formattedName = fmt.Sprintf("%s %s", displayName, AppConfig.Bridge.DisplayNameSuffix)
	}
	if formattedName != "" {
		if oldName, loaded := ghostDisplayNames.Load(targetID); !loaded || oldName.(string) != formattedName {
			err := ghost.SetDisplayName(sCtx, formattedName)
			if err != nil {
				ghostDisplayNames.Delete(targetID)
				log.Printf("[Ghost DisplayName] ID=%d: %v", targetID, err)
			} else {
				ghostDisplayNames.Store(targetID, formattedName)
				log.Printf("[Ghost DisplayName] '%s' for ID=%d", formattedName, targetID)
			}
		}
	}

	if avatarURL != "" {
		oldAvVal, loaded := ghostAvatars.Load(targetID)
		oldAv, _ := oldAvVal.(string)
		cachedMXCVal, hasMXC := ghostAvatarMXCs.Load(targetID)
		cachedMXC, _ := cachedMXCVal.(string)

		curAvatar, _ := ghost.GetOwnAvatarURL(sCtx)
		curAvatarStr := string(curAvatar.CUString())

		// Skip upload if the Synapse avatar is already set and the MAX URL has not changed.
		if curAvatarStr != "" && (curAvatarStr == cachedMXC || (loaded && oldAv == avatarURL && oldAv != "")) {
			ghostAvatars.Store(targetID, avatarURL)
			ghostAvatarMXCs.Store(targetID, curAvatarStr)
			if globalDB != nil {
				_ = globalDB.SaveContactFull(targetID, displayName, avatarURL, curAvatarStr)
			}
			return
		}

		if loaded && oldAv == avatarURL && hasMXC && cachedMXC != "" {
			return
		}

		ghostAvatars.Store(targetID, avatarURL)
		resp, err := ghost.UploadLink(sCtx, avatarURL)
		if err == nil && resp != nil && resp.ContentURI.CUString() != "" {
			mxcStr := string(resp.ContentURI.CUString())
			ghostAvatarMXCs.Store(targetID, mxcStr)
			if globalDB != nil {
				_ = globalDB.SaveContactFull(targetID, displayName, avatarURL, mxcStr)
			}
			if curAvatarStr != mxcStr {
				_ = ghost.SetAvatarURL(sCtx, resp.ContentURI)
				log.Printf("[Ghost Clean Avatar Set] ID=%d mxc=%s", targetID, mxcStr)
			}
		} else {
			log.Printf("[Ghost Avatar Upload] ID=%d: %v", targetID, err)
		}
	}
}

// normalizeTimestamp converts a Unix timestamp in seconds or milliseconds to Matrix milliseconds.
func normalizeTimestamp(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	if ts < 100_000_000_000 {
		return ts * 1000
	}
	return ts
}

// sendGhostE2EERaw sends an arbitrary message payload (including MSC extensions) as the ghost user.
// Required encryption routes these sends through the bot device.
func sendGhostE2EERaw(ctx context.Context, roomID id.RoomID, content interface{}, ghost *appservice.IntentAPI, ts int64) id.EventID {
	if roomID == "" {
		log.Printf("[Ghost Send ERROR] sendGhostE2EERaw called with empty roomID, dropping event")
		return ""
	}

	sendIntent := as.BotIntent()
	if ghost != nil {
		sendIntent = ghost
	}

	ts = normalizeTimestamp(ts)

	resp, err := sendEventWithRelayedMarker(ctx, sendIntent, roomID, event.EventMessage, content, ts)
	if err != nil {
		if AppConfig.Bridge.Encryption.Require {
			log.Printf("[E2EE] Skipped relay to %s: %v", roomID, err)
			return ""
		}
		log.Printf("[Ghost Send Error] %s → %s: %v", sendIntent.UserID, roomID, err)
		fallbackContent := content
		isRealUser := !strings.HasPrefix(string(sendIntent.UserID), "@max_") && sendIntent.UserID != as.BotMXID()
		if isRealUser {
			if msgContent, ok := content.(event.MessageEventContent); ok {
				syncPrefix := "[Синхронизация из MAX] Вы: "
				msgContent.Body = syncPrefix + msgContent.Body
				if msgContent.FormattedBody != "" {
					msgContent.FormattedBody = "<i>[Синхронизация из MAX] Вы:</i> " + msgContent.FormattedBody
				}
				fallbackContent = msgContent
			} else if msgContentPtr, ok := content.(*event.MessageEventContent); ok && msgContentPtr != nil {
				syncPrefix := "[Синхронизация из MAX] Вы: "
				cloned := *msgContentPtr
				cloned.Body = syncPrefix + cloned.Body
				if cloned.FormattedBody != "" {
					cloned.FormattedBody = "<i>[Синхронизация из MAX] Вы:</i> " + cloned.FormattedBody
				}
				fallbackContent = cloned
			}
		}

		// Fallback to bot intent.
		respFB, errFB := sendEventWithRelayedMarker(ctx, as.BotIntent(), roomID, event.EventMessage, fallbackContent, ts)
		if errFB == nil && respFB != nil && respFB.EventID != "" {
			selfRelayedEventIDs.Store(respFB.EventID, true)
			return respFB.EventID
		}
	} else if resp != nil && resp.EventID != "" {
		selfRelayedEventIDs.Store(resp.EventID, true)
		debugLog("[Ghost MSG Raw] Sent event from %s to %s (EventID=%s)", sendIntent.UserID, roomID, resp.EventID)
		return resp.EventID
	}
	return ""
}

func sendGhostE2EEEvent(ctx context.Context, roomID id.RoomID, content event.MessageEventContent, ghost *appservice.IntentAPI, ts int64) id.EventID {
	return sendGhostE2EERaw(ctx, roomID, content, ghost, ts)
}

func sendGhostE2EESticker(ctx context.Context, roomID id.RoomID, content event.MessageEventContent, ghost *appservice.IntentAPI, ts int64) id.EventID {
	if roomID == "" {
		log.Printf("[Ghost Send ERROR] sendGhostE2EESticker called with empty roomID, dropping sticker")
		return ""
	}

	sendIntent := as.BotIntent()
	if ghost != nil {
		sendIntent = ghost
	}

	ts = normalizeTimestamp(ts)

	resp, err := sendEventWithRelayedMarker(ctx, sendIntent, roomID, event.EventSticker, content, ts)
	if err != nil {
		if AppConfig.Bridge.Encryption.Require {
			log.Printf("[E2EE] Skipped relay to %s: %v", roomID, err)
			return ""
		}
		log.Printf("[Ghost Sticker Send Error] %s → %s: %v", sendIntent.UserID, roomID, err)
		respFB, errFB := sendEventWithRelayedMarker(ctx, as.BotIntent(), roomID, event.EventSticker, content, ts)
		if errFB == nil && respFB != nil && respFB.EventID != "" {
			selfRelayedEventIDs.Store(respFB.EventID, true)
			return respFB.EventID
		}
	} else if resp != nil && resp.EventID != "" {
		selfRelayedEventIDs.Store(resp.EventID, true)
		log.Printf("[Ghost Sticker] Sent sticker from %s to %s (EventID=%s)", sendIntent.UserID, roomID, resp.EventID)
		return resp.EventID
	}
	return ""
}

func sendGhostE2EEReaction(ctx context.Context, roomID id.RoomID, targetEventID id.EventID, emoji string, ghost *appservice.IntentAPI, ts int64) id.EventID {
	if roomID == "" {
		log.Printf("[Ghost Send ERROR] sendGhostE2EEReaction called with empty roomID, dropping reaction")
		return ""
	}

	sendIntent := as.BotIntent()
	if ghost != nil {
		sendIntent = ghost
	}

	if sendIntent != nil && roomID != "" {
		_ = sendIntent.EnsureJoined(ctx, roomID)
	}

	ts = normalizeTimestamp(ts)

	content := event.MessageEventContent{
		RelatesTo: &event.RelatesTo{
			Type:    event.RelAnnotation,
			EventID: targetEventID,
			Key:     emoji,
		},
	}
	resp, err := sendEventWithRelayedMarker(ctx, sendIntent, roomID, event.EventReaction, content, ts)
	if err != nil {
		if AppConfig.Bridge.Encryption.Require {
			log.Printf("[E2EE] Skipped relay to %s: %v", roomID, err)
			return ""
		}
		log.Printf("[Ghost Reaction Send Error] %s → %s: %v", sendIntent.UserID, roomID, err)
		if strings.Contains(err.Error(), "M_DUPLICATE_ANNOTATION") {
			return ""
		}
		_ = as.BotIntent().EnsureJoined(ctx, roomID)
		respFB, errFB := sendEventWithRelayedMarker(ctx, as.BotIntent(), roomID, event.EventReaction, content, ts)
		if errFB != nil {
			log.Printf("[Bot Reaction Fallback Error] %s → %s: %v", as.BotMXID(), roomID, errFB)
		} else if respFB != nil && respFB.EventID != "" {
			selfRelayedEventIDs.Store(respFB.EventID, true)
			return respFB.EventID
		}
	} else if resp != nil && resp.EventID != "" {
		selfRelayedEventIDs.Store(resp.EventID, true)
		log.Printf("[Ghost Reaction] Sent m.reaction (%s) on %s from %s to %s (EventID=%s)", emoji, targetEventID, sendIntent.UserID, roomID, resp.EventID)
		return resp.EventID
	}
	return ""
}

// sendGhostE2EEMessage sends a text message as the ghost user.
func sendGhostE2EEMessage(ctx context.Context, roomID id.RoomID, msg string, ghost *appservice.IntentAPI, ts int64) id.EventID {
	content := event.MessageEventContent{
		MsgType: event.MsgText,
		Body:    msg,
	}
	if strings.Contains(msg, "<") && strings.Contains(msg, ">") {
		content.Format = event.FormatHTML
		content.FormattedBody = strings.ReplaceAll(msg, "\n", "<br/>")
		content.Body = stripHTMLTags(msg)
	}
	return sendGhostE2EEEvent(ctx, roomID, content, ghost, ts)
}

// sendGhostE2EEEdit sends an m.replace edit event for targetEventID.
func sendGhostE2EEEdit(ctx context.Context, roomID id.RoomID, targetEventID id.EventID, newText string, ghost *appservice.IntentAPI, ts int64) id.EventID {
	if roomID == "" {
		log.Printf("[Ghost Send ERROR] sendGhostE2EEEdit called with empty roomID, dropping edit")
		return ""
	}
	sendIntent := as.BotIntent()
	if ghost != nil {
		sendIntent = ghost
	}

	ts = normalizeTimestamp(ts)

	content := event.MessageEventContent{
		MsgType: event.MsgText,
		Body:    "* " + stripHTMLTags(newText),
		NewContent: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    stripHTMLTags(newText),
		},
		RelatesTo: &event.RelatesTo{
			Type:    event.RelReplace,
			EventID: targetEventID,
		},
	}
	if strings.Contains(newText, "<") && strings.Contains(newText, ">") {
		content.Format = event.FormatHTML
		content.FormattedBody = "* " + strings.ReplaceAll(newText, "\n", "<br/>")
		content.NewContent.Format = event.FormatHTML
		content.NewContent.FormattedBody = strings.ReplaceAll(newText, "\n", "<br/>")
	}

	resp, err := sendEventWithRelayedMarker(ctx, sendIntent, roomID, event.EventMessage, content, ts)
	if err != nil {
		if AppConfig.Bridge.Encryption.Require {
			log.Printf("[E2EE] Skipped relay to %s: %v", roomID, err)
			return ""
		}
		log.Printf("[Ghost Edit Send Error] %s → %s: %v", sendIntent.UserID, roomID, err)
		respFB, errFB := sendEventWithRelayedMarker(ctx, as.BotIntent(), roomID, event.EventMessage, content, ts)
		if errFB == nil && respFB != nil && respFB.EventID != "" {
			selfRelayedEventIDs.Store(respFB.EventID, true)
			return respFB.EventID
		}
	} else if resp != nil && resp.EventID != "" {
		selfRelayedEventIDs.Store(resp.EventID, true)
		log.Printf("[Ghost Edit SUCCESS] Edited event %s in room %s", targetEventID, roomID)
		return resp.EventID
	}
	return ""
}

// sendGhostE2EEReply sends a reply message to roomID.
// When targetEventID is known, it formats a standard Matrix rich reply (m.in_reply_to);
// otherwise it falls back to a visual HTML blockquote with the quoted author's name.
func sendGhostE2EEReply(ctx context.Context, roomID id.RoomID, targetEventID id.EventID, repliedSenderMXID string, repliedSenderName string, repliedText string, replyText string, ghost *appservice.IntentAPI, ts int64) id.EventID {
	if roomID == "" {
		log.Printf("[Ghost Send ERROR] sendGhostE2EEReply called with empty roomID, dropping reply")
		return ""
	}
	sendIntent := as.BotIntent()
	if ghost != nil {
		sendIntent = ghost
	}

	ts = normalizeTimestamp(ts)

	authorTitle := repliedSenderName
	if authorTitle == "" {
		authorTitle = repliedSenderMXID
	}

	replyHTML := strings.ReplaceAll(html.EscapeString(replyText), "\n", "<br />")
	plainReply := replyText
	if strings.Contains(replyText, "<") && strings.Contains(replyText, ">") {
		replyHTML = strings.ReplaceAll(replyText, "\n", "<br />")
		plainReply = stripHTMLTags(replyText)
	}

	var content event.MessageEventContent
	if targetEventID != "" {
		// Standard Matrix rich reply (MSC2676).
		formattedBody := fmt.Sprintf(`<mx-reply><blockquote><a href="https://matrix.to/#/%s/%s">In reply to</a> <a href="https://matrix.to/#/%s">%s</a><br />%s</blockquote></mx-reply>%s`,
			roomID, targetEventID, repliedSenderMXID, html.EscapeString(authorTitle),
			strings.ReplaceAll(html.EscapeString(repliedText), "\n", "<br />"),
			replyHTML)

		quotedLines := strings.Split(repliedText, "\n")
		var quotedBody strings.Builder
		quotedBody.WriteString(fmt.Sprintf("> <%s>", authorTitle))
		for i, line := range quotedLines {
			if i == 0 {
				quotedBody.WriteString(" " + line)
			} else {
				quotedBody.WriteString("\n> " + line)
			}
		}
		plainBody := fmt.Sprintf("%s\n\n%s", quotedBody.String(), plainReply)

		content = event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          plainBody,
			Format:        event.FormatHTML,
			FormattedBody: formattedBody,
			RelatesTo: &event.RelatesTo{
				InReplyTo: &event.InReplyTo{
					EventID: targetEventID,
				},
			},
		}
	} else {
		// Fallback for replies to historical MAX messages not present in Matrix.
		formattedBody := fmt.Sprintf(`<blockquote><b>%s:</b><br />%s</blockquote>%s`,
			html.EscapeString(authorTitle),
			strings.ReplaceAll(html.EscapeString(repliedText), "\n", "<br />"),
			replyHTML)

		quotedLines := strings.Split(repliedText, "\n")
		var quotedBody strings.Builder
		quotedBody.WriteString(fmt.Sprintf("> <%s>", authorTitle))
		for i, line := range quotedLines {
			if i == 0 {
				quotedBody.WriteString(" " + line)
			} else {
				quotedBody.WriteString("\n> " + line)
			}
		}
		plainBody := fmt.Sprintf("%s\n\n%s", quotedBody.String(), plainReply)

		content = event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          plainBody,
			Format:        event.FormatHTML,
			FormattedBody: formattedBody,
		}
	}

	resp, err := sendEventWithRelayedMarker(ctx, sendIntent, roomID, event.EventMessage, content, ts)
	if err != nil {
		if AppConfig.Bridge.Encryption.Require {
			log.Printf("[E2EE] Skipped relay to %s: %v", roomID, err)
			return ""
		}
		log.Printf("[Ghost Reply Send Error] %s → %s: %v", sendIntent.UserID, roomID, err)
		fallbackContent := content
		isRealUser := !strings.HasPrefix(string(sendIntent.UserID), "@max_") && sendIntent.UserID != as.BotMXID()
		if isRealUser {
			syncPrefix := "[Синхронизация из MAX] Вы: "
			fallbackContent.Body = syncPrefix + fallbackContent.Body
			if fallbackContent.FormattedBody != "" {
				fallbackContent.FormattedBody = "<i>[Синхронизация из MAX] Вы:</i> " + fallbackContent.FormattedBody
			}
		}

		respFB, errFB := sendEventWithRelayedMarker(ctx, as.BotIntent(), roomID, event.EventMessage, fallbackContent, ts)
		if errFB == nil && respFB != nil && respFB.EventID != "" {
			selfRelayedEventIDs.Store(respFB.EventID, true)
			return respFB.EventID
		}
	} else if resp != nil && resp.EventID != "" {
		selfRelayedEventIDs.Store(resp.EventID, true)
		log.Printf("[Ghost Reply SUCCESS] Sent reply (targetEvent=%s) in room %s", targetEventID, roomID)
		return resp.EventID
	}
	return ""
}

// isSelfGhostForRoom reports whether ghostMXID is the room owner's own MAX ghost.
func isSelfGhostForRoom(ghostMXID id.UserID, roomID id.RoomID) bool {
	if ghostMXID == "" || roomID == "" {
		return false
	}
	if u := findUserByRoomID(roomID); u != nil && u.MaxViewerID != 0 {
		if ghostMXID == getGhostMXID(u.MaxViewerID) {
			return true
		}
	}
	if globalUserManager != nil {
		for _, u := range globalUserManager.GetAllUsers() {
			if u != nil && u.MaxViewerID != 0 && ghostMXID == getGhostMXID(u.MaxViewerID) {
				u.mu.RLock()
				for _, rid := range u.PortalRooms {
					if rid == roomID {
						u.mu.RUnlock()
						return true
					}
				}
				u.mu.RUnlock()
			}
		}
	}
	return false
}

// isUserInRoom reports whether mxid is currently joined to roomID.
func isUserInRoom(ctx context.Context, mxid id.UserID, roomID id.RoomID) bool {
	if mxid == "" || roomID == "" {
		return false
	}
	membershipKey := string(mxid) + ":" + string(roomID)
	if _, ok := ghostRoomMembership.Load(membershipKey); ok {
		return true
	}
	// Fall back to Synapse joined members when the local cache is cold (e.g. after restart).
	members, err := as.BotIntent().JoinedMembers(ctx, roomID)
	if err == nil && members != nil {
		for m := range members.Joined {
			ghostRoomMembership.Store(string(m)+":"+string(roomID), true)
		}
		if _, ok := ghostRoomMembership.Load(membershipKey); ok {
			return true
		}
	}
	return false
}

// ensureGhostInRoom invites the ghost via the bot and joins it to roomID.
func ensureGhostInRoom(ctx context.Context, ghost *appservice.IntentAPI, roomID id.RoomID) {
	if ghost == nil || roomID == "" {
		return
	}

	// Never invite the room owner's own MAX ghost into their portal.
	if isSelfGhostForRoom(ghost.UserID, roomID) {
		debugLog("[Ghost Guard] Prevented self-ghost %s from being invited to room %s", ghost.UserID, roomID)
		return
	}

	membershipKey := string(ghost.UserID) + ":" + string(roomID)
	if _, alreadyInRoom := ghostRoomMembership.Load(membershipKey); alreadyInRoom {
		return
	}

	// Configure ghost profile before joining to avoid profile-change spam in the room timeline.
	targetID := parseGhostTargetID(ghost.UserID)
	if targetID != 0 {
		prepareGhostProfile(ctx, ghost, targetID)
	}

	_, err := as.BotIntent().InviteUser(ctx, roomID, &mautrix.ReqInviteUser{UserID: ghost.UserID})
	if err != nil {
		debugLog("[Ghost] InviteUser %s to %s: %v", ghost.UserID, roomID, err)
	}

	if err := ghost.EnsureJoined(ctx, roomID); err != nil {
		log.Printf("[Ghost] EnsureJoined %s in %s: %v", ghost.UserID, roomID, err)
	} else {
		ghostRoomMembership.Store(membershipKey, true)
		if targetID > 0 && AppConfig.Sync.TrackGhostUsage && globalDB != nil {
			globalDB.recordGhostJoin(targetID, roomID)
		}
		debugLog("[Ghost] Ghost %s joined room %s", ghost.UserID, roomID)
	}
}

// resolveUnresolvedGhosts finds portal members with placeholder max_<id> display names
// and batch-resolves their profiles from MAX.
func resolveUnresolvedGhosts(ctx context.Context) {
	portalRooms := make([]id.RoomID, 0)
	if globalUserManager != nil {
		for _, u := range globalUserManager.GetAllUsers() {
			u.mu.RLock()
			for _, rID := range u.PortalRooms {
				if rID != "" {
					portalRooms = append(portalRooms, rID)
				}
			}
			u.mu.RUnlock()
		}
	}

	unresolvedUIDs := make(map[int64]bool)

	for _, roomID := range portalRooms {
		resp, err := as.BotIntent().JoinedMembers(ctx, roomID)
		if err != nil || resp == nil {
			continue
		}
		for mxid, member := range resp.Joined {
			localpart := mxid.Localpart()
			if strings.HasPrefix(localpart, "max_") {
				uid := parseMaxInt64(strings.TrimPrefix(localpart, "max_"))
				if uid > 0 {
					if member.DisplayName == "" || member.DisplayName == localpart || strings.HasPrefix(member.DisplayName, "max_") {
						unresolvedUIDs[uid] = true
					}
				}
			}
		}
	}

	if len(unresolvedUIDs) == 0 {
		return
	}

	uids := make([]int64, 0, len(unresolvedUIDs))
	for uid := range unresolvedUIDs {
		// Invalidate cached name since the room state still shows a placeholder.
		ghostDisplayNames.Delete(uid)

		var realName, avatarURL string
		if name, ok := getKnownContactTitle(uid); ok && name != "" {
			realName = name
		} else if globalDB != nil {
			dbName, dbAv, _ := globalDB.GetContact(uid)
			if dbName != "" && !strings.HasPrefix(dbName, "Пользователь ") {
				realName = dbName
				contactNames.Store(uid, realName)
			}
			if dbAv != "" {
				avatarURL = dbAv
			}
		}

		if realName != "" {
			ghost := getGhostIntent(ctx, uid)
			if ghost != nil {
				syncGhostProfile(ctx, ghost, uid, realName, avatarURL)
			}
			continue
		}
		uids = append(uids, uid)
	}

	if len(uids) == 0 {
		return
	}

	log.Printf("[Ghost Resolver] Resolving profiles for %d unresolved ghosts: %v", len(uids), uids)
	resolved := resolveContactsBatchForUser(ctx, nil, uids)
	for uid, info := range resolved {
		if info.name != "" || info.avatarURL != "" {
			ghost := getGhostIntent(ctx, uid)
			if ghost != nil {
				syncGhostProfile(ctx, ghost, uid, info.name, info.avatarURL)
			}
		}
	}
}

// cleanupSelfGhostsForUser removes the owner's own MAX ghost from any of their portal rooms.
func cleanupSelfGhostsForUser(ctx context.Context, u *User) {
	if u == nil || as == nil {
		return
	}
	u.mu.RLock()
	viewerID := u.MaxViewerID
	rooms := make([]id.RoomID, 0, len(u.PortalRooms))
	for _, rid := range u.PortalRooms {
		if rid != "" {
			rooms = append(rooms, rid)
		}
	}
	u.mu.RUnlock()

	if viewerID == 0 || len(rooms) == 0 {
		return
	}

	selfGhostID := getGhostMXID(viewerID)
	selfGhostIntent := as.Intent(selfGhostID)

	for _, roomID := range rooms {
		resp, err := as.BotIntent().JoinedMembers(ctx, roomID)
		if err != nil || resp == nil {
			continue
		}
		if _, ok := resp.Joined[selfGhostID]; ok {
			_, leaveErr := selfGhostIntent.LeaveRoom(ctx, roomID)
			if leaveErr != nil {
				log.Printf("[Ghost Cleanup] Failed to remove self-ghost %s from room %s: %v", selfGhostID, roomID, leaveErr)
			} else {
				log.Printf("[Ghost Cleanup] Removed self-ghost %s from room %s (user %s)", selfGhostID, roomID, u.MXID)
			}
		}
	}
}

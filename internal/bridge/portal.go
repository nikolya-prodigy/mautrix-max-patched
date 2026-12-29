package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var (
	savedMessagesMXCCache string
	savedMessagesMXCMu    sync.Mutex
	roomToChatID          sync.Map // id.RoomID -> int64
	syncRunningUsers      sync.Map // string(user.MXID) -> bool
	portalCreateLocks     sync.Map // "mxid:chatID" -> *sync.Mutex
)

func lockPortalCreation(userMXID id.UserID, chatID int64) func() {
	return acquireKeyedMutex(&portalCreateLocks, fmt.Sprintf("%s:%d", userMXID, chatID))
}

func GetChatIDForRoom(roomID id.RoomID) int64 {
	if val, ok := roomToChatID.Load(roomID); ok {
		return val.(int64)
	}
	if globalDB != nil {
		p, err := globalDB.GetPortalByRoomID(roomID)
		if err == nil && p != nil {
			roomToChatID.Store(roomID, p.ChatID)
			return p.ChatID
		}
	}
	return 0
}

func SetRoomChatIDMapping(roomID id.RoomID, chatID int64) {
	if roomID != "" && chatID != 0 {
		roomToChatID.Store(roomID, chatID)
	}
}

func DeleteRoomChatIDMapping(roomID id.RoomID) {
	if roomID != "" {
		roomToChatID.Delete(roomID)
	}
}

func ensureControlAlias(ctx context.Context, aliasMXID id.RoomAlias, targetRoomID id.RoomID) {
	// No-op: aliases are optional and not forced to avoid M_EXCLUSIVE conflicts.
}

func resolveOrCreateSpaceForUser(ctx context.Context, as *appservice.AppService, u *User, forceInvite bool) id.RoomID {
	return ensureSpaceRoomForUser(ctx, as, u)
}

func ensureSpaceRoomForUser(ctx context.Context, as *appservice.AppService, u *User) id.RoomID {
	if u == nil {
		return ""
	}

	forceInvite := true
	userName := u.Localpart()
	if userName == "" {
		userName = string(u.MXID)
	}
	userMXID := u.MXID
	if userMXID == "" {
		return ""
	}

	isAdmin := (userMXID != "" && userMXID == GetAdminMXID())

	checkSpaceValid := func(roomID id.RoomID) bool {
		if roomID == "" {
			return false
		}
		errName := as.BotIntent().EnsureJoined(ctx, roomID)
		if errName != nil {
			log.Printf("[Space Verify] Bot cannot access Space %s: %v", roomID, errName)
			return false
		}
		if forceInvite {
			_, errInvite := as.BotIntent().InviteUser(ctx, roomID, &mautrix.ReqInviteUser{UserID: userMXID})
			if errInvite != nil && !strings.Contains(errInvite.Error(), "already in the room") {
				log.Printf("[Space Verify] Failed to invite user %s to space %s: %v", userMXID, roomID, errInvite)
			}
		}
		return true
	}

	u.mu.RLock()
	existingID := u.SpaceRoomID
	u.mu.RUnlock()
	if existingID != "" {
		if checkSpaceValid(existingID) {
			return existingID
		}
		u.mu.Lock()
		u.SpaceRoomID = ""
		u.mu.Unlock()
		_ = u.SaveToDB()
	}

	spaceAlias := "max_space"
	if !isAdmin {
		spaceAlias = fmt.Sprintf("max_space_%s", userName)
	}
	aliasMXID := id.RoomAlias(fmt.Sprintf("#%s:%s", spaceAlias, as.HomeserverDomain))

	respAlias, err := as.BotIntent().ResolveAlias(ctx, aliasMXID)
	if err == nil && respAlias != nil && respAlias.RoomID != "" {
		if checkSpaceValid(respAlias.RoomID) {
			u.mu.Lock()
			u.SpaceRoomID = respAlias.RoomID
			u.mu.Unlock()
			_ = u.SaveToDB()
			return respAlias.RoomID
		}
		_, _ = as.BotIntent().Client.DeleteAlias(ctx, aliasMXID)
	}

	if !forceInvite {
		return ""
	}

	spaceName := fmt.Sprintf(DefaultSpaceName, userName)
	log.Printf("[Space Creating] Creating MAX Space '%s' for %s...", spaceName, userMXID)

	initialState := []*event.Event{
		{
			Type:     event.StateHistoryVisibility,
			StateKey: ptr(""),
			Content:  event.Content{Parsed: &event.HistoryVisibilityEventContent{HistoryVisibility: event.HistoryVisibilityShared}},
		},
	}
	if av := GetBotAvatarMXC(); av != "" {
		initialState = append(initialState, &event.Event{
			Type:     event.StateRoomAvatar,
			StateKey: ptr(""),
			Content:  event.Content{Parsed: &event.RoomAvatarEventContent{URL: id.ContentURIString(av)}},
		})
	}

	req := &mautrix.ReqCreateRoom{
		Name:            spaceName,
		Topic:           "Сгруппированные диалоги и личные заметки из мессенджера MAX",
		RoomAliasName:   spaceAlias,
		Visibility:      "private",
		CreationContent: map[string]interface{}{"type": event.RoomTypeSpace},
		InitialState:    initialState,
	}

	createResp, err := as.BotIntent().CreateRoom(ctx, req)
	if err != nil {
		log.Printf("[Space Alias Retry] Creation with alias failed: %v. Retrying without alias...", err)
		req.RoomAliasName = ""
		createResp, err = as.BotIntent().CreateRoom(ctx, req)
		if err != nil {
			log.Printf("[Space Error] Failed to create Space room: %v", err)
			return ""
		}
		_, _ = as.BotIntent().Client.CreateAlias(ctx, aliasMXID, createResp.RoomID)
	}

	_, errInvite := as.BotIntent().InviteUser(ctx, createResp.RoomID, &mautrix.ReqInviteUser{UserID: userMXID})
	if errInvite != nil {
		log.Printf("[Space Warning] Failed to invite user %s to space %s: %v", userMXID, createResp.RoomID, errInvite)
	}

	_, _ = as.BotIntent().SendStateEvent(ctx, createResp.RoomID, event.StateRoomAvatar, "", map[string]interface{}{
		"url": GetBotAvatarMXC(),
	})

	var ctrlRoom id.RoomID
	u.mu.Lock()
	u.SpaceRoomID = createResp.RoomID
	ctrlRoom = u.ControlRoomID
	u.mu.Unlock()
	_ = u.SaveToDB()

	if ctrlRoom != "" {
		ensureSpaceChild(ctx, createResp.RoomID, ctrlRoom, false)
		targetLink := string(aliasMXID)
		if targetLink == "" {
			targetLink = string(createResp.RoomID)
		}
		sendEncryptedNotice(ctx, ctrlRoom, fmt.Sprintf("<b>Создано Пространство MAX!</b><br/>Если оно не отобразилось автоматически в списке комнат, нажмите для входа: <a href=\"https://matrix.to/#/%s\">#%s</a>", targetLink, spaceAlias))
	}

	log.Printf("[Space Created] MAX Space room ID: %s for user %s", createResp.RoomID, userMXID)
	return createResp.RoomID
}

func ensureRoomName(ctx context.Context, roomID id.RoomID, wantName string) {
	if roomID == "" || wantName == "" || as == nil {
		return
	}
	var curName event.RoomNameEventContent
	if err := as.BotIntent().StateEvent(ctx, roomID, event.StateRoomName, "", &curName); err == nil && curName.Name == wantName {
		return
	}
	_, err := as.BotIntent().SendStateEvent(ctx, roomID, event.StateRoomName, "", map[string]interface{}{
		"name": wantName,
	})
	if err != nil {
		log.Printf("[Room Rename] Failed to rename room %s to '%s': %v", roomID, wantName, err)
	} else {
		log.Printf("[Room Rename] Synced room %s title to '%s'", roomID, wantName)
	}
}

func ensureRoomAvatarURL(ctx context.Context, roomID id.RoomID, wantMXC string) {
	if roomID == "" || wantMXC == "" || as == nil {
		return
	}
	var curAvatar event.RoomAvatarEventContent
	if err := as.BotIntent().StateEvent(ctx, roomID, event.StateRoomAvatar, "", &curAvatar); err == nil && string(curAvatar.URL) == wantMXC {
		return
	}
	_, _ = as.BotIntent().SendStateEvent(ctx, roomID, event.StateRoomAvatar, "", map[string]interface{}{
		"url": wantMXC,
	})
}

func ensureSpaceChild(ctx context.Context, spaceID, childRoomID id.RoomID, suggested bool) {
	if spaceID == "" || childRoomID == "" || as == nil {
		return
	}
	var curChild event.SpaceChildEventContent
	errChild := as.BotIntent().StateEvent(ctx, spaceID, event.StateSpaceChild, string(childRoomID), &curChild)
	if errChild != nil || len(curChild.Via) == 0 || curChild.Suggested != suggested {
		content := map[string]interface{}{
			"via": []string{as.HomeserverDomain},
		}
		if suggested {
			content["suggested"] = true
		}
		_, _ = as.BotIntent().SendStateEvent(ctx, spaceID, event.StateSpaceChild, string(childRoomID), content)
	}

	var curParent event.SpaceParentEventContent
	errParent := as.BotIntent().StateEvent(ctx, childRoomID, event.StateSpaceParent, string(spaceID), &curParent)
	if errParent != nil || len(curParent.Via) == 0 || !curParent.Canonical {
		_, _ = as.BotIntent().SendStateEvent(ctx, childRoomID, event.StateSpaceParent, string(spaceID), map[string]interface{}{
			"via":       []string{as.HomeserverDomain},
			"canonical": true,
		})
	}
}

func ensureSpaceAndPortalsForUser(ctx context.Context, u *User, forceInvite bool) {
	if u == nil {
		return
	}
	userKey := string(u.MXID)
	if _, loaded := syncRunningUsers.LoadOrStore(userKey, true); loaded {
		return
	}
	defer syncRunningUsers.Delete(userKey)

	userMXID := u.MXID
	ctrlID := u.GetControlRoom()
	spaceID := u.GetSpaceRoom()
	if spaceID == "" {
		spaceID = resolveOrCreateSpaceForUser(ctx, as, u, false)
	}
	if spaceID != "" && ctrlID != "" {
		ensureSpaceChild(ctx, spaceID, ctrlID, false)
	}
	if ctrlID != "" {
		_ = as.BotIntent().EnsureJoined(ctx, ctrlID)
		ensureRoomName(ctx, ctrlID, BotDisplayName)
		if av := GetBotAvatarMXC(); av != "" {
			ensureRoomAvatarURL(ctx, ctrlID, av)
		}
	}

	u.mu.RLock()
	portalMap := make(map[int64]id.RoomID, len(u.PortalRooms))
	for cid, rid := range u.PortalRooms {
		if AppConfig.Sync.ManualPortals && u.PortalIgnored[cid] {
			continue
		}
		portalMap[cid] = rid
	}
	u.mu.RUnlock()

	if forceInvite {
		for cid, rid := range portalMap {
			if rid != "" {
				_, errInvite := as.BotIntent().InviteUser(ctx, rid, &mautrix.ReqInviteUser{UserID: userMXID})
				if errInvite != nil {
					log.Printf("[Ensure Invites %s] Invite user to room %s (ChatID: %d): %v", userMXID, rid, cid, errInvite)
					if !strings.Contains(errInvite.Error(), "already in the room") {
						log.Printf("[Portal Repair %s] Purging invalid portal room %s...", userMXID, rid)
						u.DeletePortal(cid)
					}
				} else {
					log.Printf("[Ensure Invites %s] Successfully invited to room %s (ChatID: %d)", userMXID, rid, cid)
				}
			}
		}
	}
	for _, rid := range portalMap {
		if rid != "" && spaceID != "" {
			ensureSpaceChild(ctx, spaceID, rid, true)
		}
	}

	for cid, rid := range portalMap {
		if rid != "" {
			// Channel write access is controlled by MAX. A reconnect must
			// not turn a reader into a moderator.
			kind := u.GetPortalChatType(cid)
			if kind == "DIALOG" && AppConfig.Sync.EncryptedGhosts {
				ghost := u.encryptedPortalGhost(ctx, cid, 0, rid, false)
				if ghost != nil && AppConfig.Bridge.Encryption.signedRoom(rid, u.MXID) {
					if err := prepareSender(ctx, rid, u.MXID, ghost.UserID); err != nil {
						log.Printf("[Signed sender] Preparation failed: %v", err)
					}
				}
			}
			if kind != "CHANNEL" && kind != "BROADCAST" && !isMaxSystemBotChatIDForUser(u, cid) {
				ensureUserModeratorInRoom(ctx, as, rid, userMXID)
			}
			title := u.GetPortalTitle(cid)
			if title == "" || strings.HasPrefix(title, "Пользователь ") || strings.HasPrefix(title, "Чат ") || strings.HasPrefix(title, "MAX Chat") {
				continue
			}
			ensureRoomName(ctx, rid, title)
		}
	}

	syncAllDirectPortals(u, portalMap)
}

// Background events may use an existing portal but must never discover one
// by alias, repair it or create it when manual approval is enabled.
func getOrCreatePortalRoom(ctx context.Context, as *appservice.AppService, user *User, chatID int64, title string, chatType string, topic string) id.RoomID {
	if AppConfig.Sync.ManualPortals {
		return user.GetPortalRoom(chatID)
	}
	return openPortalRoom(ctx, as, user, chatID, title, chatType, topic)
}

func openIncomingDM(ctx context.Context, user *User, chatID int64) id.RoomID {
	return createPortal(ctx, as, user, chatID, getContactTitleForUser(user, chatID), "DIALOG", "", true)
}

// openPortalRoom is called directly only for explicit user actions.
func openPortalRoom(ctx context.Context, as *appservice.AppService, user *User, chatID int64, title string, chatType string, topic string) id.RoomID {
	return createPortal(ctx, as, user, chatID, title, chatType, topic, false)
}

func createPortal(ctx context.Context, as *appservice.AppService, user *User, chatID int64, title, chatType, topic string, incomingDM bool) id.RoomID {
	if user == nil {
		log.Printf("[getOrCreatePortalRoom ERROR] Cannot create portal room for nil user (chatID=%d, title=%q)", chatID, title)
		return ""
	}
	userMXID := user.MXID

	if (chatType == "GROUP" || chatType == "CHANNEL" || chatType == "BROADCAST") && chatID > 0 {
		chatID = -chatID
	}
	if chatID == 0 || isSavedMessagesChatIDForUser(user, chatID) {
		if savedID := getSavedMessagesChatIDForUser(user); savedID != 0 {
			chatID = savedID
		}
		title = SavedMessagesTitle
	} else if isMaxSystemBotChatIDForUser(user, chatID) {
		title = MaxSystemBotTitle
		chatType = "CHANNEL"
	}

	unlockPortal := lockPortalCreation(userMXID, chatID)
	defer unlockPortal()

	if incomingDM {
		user.mu.RLock()
		hidden, linked := user.PortalIgnored[chatID], user.PortalRooms[chatID]
		user.mu.RUnlock()
		if hidden {
			return ""
		}
		if linked != "" {
			return linked
		}
	}

	if title == "" || strings.HasPrefix(title, "MAX Chat") {
		if knownTitle, ok := getKnownContactTitleForUser(user, chatID); ok && knownTitle != "" {
			title = knownTitle
		}
	}

	var aliasName string
	userLocal := ""
	if user != nil {
		userLocal = user.MXID.Localpart()
	}
	if chatID < 0 {
		if user != nil && user.MXID != GetAdminMXID() {
			aliasName = fmt.Sprintf("max_group_%d_%s", -chatID, userLocal)
		} else {
			aliasName = fmt.Sprintf("max_group_%d", -chatID)
		}
	} else if user != nil && user.MXID != GetAdminMXID() {
		aliasName = fmt.Sprintf("max_chat_%d_%s", chatID, userLocal)
	} else {
		aliasName = fmt.Sprintf("max_chat_%d", chatID)
	}
	aliasMXID := id.RoomAlias(fmt.Sprintf("#%s:%s", aliasName, as.HomeserverDomain))

	var existingRoomID id.RoomID
	var exists bool
	if user != nil {
		user.mu.RLock()
		existingRoomID, exists = user.PortalRooms[chatID]
		user.mu.RUnlock()
	}
	if !exists && user != nil && user.DB != nil {
		p, err := user.DB.GetPortal(chatID, user.MXID)
		if err == nil && p != nil && p.RoomID != "" {
			existingRoomID = p.RoomID
			exists = true
			user.mu.Lock()
			user.PortalRooms[chatID] = p.RoomID
			user.mu.Unlock()
			SetRoomChatIDMapping(p.RoomID, chatID)
		}
	}

	if exists && existingRoomID != "" {
		// Verify room accessibility synchronously.
		errJoin := as.BotIntent().EnsureJoined(ctx, existingRoomID)
		if errJoin != nil {
			log.Printf("[Portal Stale Purge] Bot cannot access cached room %s for ChatID=%d (%v). Purging from cache...", existingRoomID, chatID, errJoin)
			if user != nil {
				user.DeletePortal(chatID)
			}
			DeleteRoomChatIDMapping(existingRoomID)
		} else {
			// Verify and refresh the canonical room alias.
			go func(rID id.RoomID, targetAlias id.RoomAlias) {
				var curCanonical event.CanonicalAliasEventContent
				if errCan := as.BotIntent().StateEvent(ctx, rID, event.StateCanonicalAlias, "", &curCanonical); errCan != nil || curCanonical.Alias != targetAlias {
					_, _ = as.BotIntent().CreateAlias(ctx, targetAlias, rID)
					_, errSetCan := as.BotIntent().SendStateEvent(ctx, rID, event.StateCanonicalAlias, "", &event.CanonicalAliasEventContent{
						Alias: targetAlias,
					})
					if errSetCan == nil {
						log.Printf("[Canonical Alias] Updated room %s canonical alias to %s", rID, targetAlias)
					}
				}
			}(existingRoomID, aliasMXID)

			if AppConfig.Bridge.Encryption.Default {
				go func(rID id.RoomID, cID int64) {
					_, err := as.BotIntent().SendStateEvent(ctx, rID, event.StateEncryption, "",
						&event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1})
					if err == nil {
						log.Printf("[Portal Encrypt] E2EE verified on cached room %s (chatID=%d)", rID, cID)
					}
				}(existingRoomID, chatID)
			}
			return existingRoomID
		}
	}

	// A live DM must never adopt an unrelated room via a pre-existing alias.
	var respAlias *mautrix.RespAliasResolve
	var err error
	if !incomingDM {
		respAlias, err = as.BotIntent().ResolveAlias(ctx, aliasMXID)
	}
	if err == nil && respAlias != nil && respAlias.RoomID != "" {
		errJoin := as.BotIntent().EnsureJoined(ctx, respAlias.RoomID)
		if errJoin != nil {
			log.Printf("[Portal Repair] Bot cannot access room %s (%v), unlinking alias %s to recreate portal...", respAlias.RoomID, errJoin, aliasMXID)
			_, _ = as.BotIntent().Client.DeleteAlias(ctx, aliasMXID)
		} else {
			SetRoomChatIDMapping(respAlias.RoomID, chatID)
			if user != nil {
				user.mu.Lock()
				user.PortalRooms[chatID] = respAlias.RoomID
				if title != "" {
					user.PortalTitles[chatID] = title
				}
				user.mu.Unlock()
				user.SavePortal(chatID)
			}

			if title != "" && title != fmt.Sprintf("MAX Chat %d", chatID) {
				_, errRename := as.BotIntent().SendStateEvent(ctx, respAlias.RoomID, event.StateRoomName, "", map[string]interface{}{
					"name": title,
				})
				if errRename != nil {
					log.Printf("[Room Rename] Failed to rename cached room %s to '%s': %v", respAlias.RoomID, title, errRename)
				}
			}

			if AppConfig.Bridge.AvatarBadge {
				var cachedRawAv string
				var pID int64
				if AppConfig.Sync.IsolateContacts {
					cachedRawAv = user.privatePortalAvatar(chatID)
				} else if user != nil {
					cachedRawAv = user.GetPortalAvatar(chatID)
					if cachedRawAv == "" {
						if mappedUID, ok := user.ChatToUserID.Load(chatID); ok {
							pID = mappedUID.(int64)
						} else if mappedUID, ok := chatToUserID.Load(chatID); ok {
							pID = mappedUID.(int64)
						} else if user.MaxViewerID != 0 && chatID > 0 {
							pID = user.MaxViewerID ^ chatID
						}
						if pID != 0 {
							cachedRawAv = user.GetPortalAvatar(pID)
						}
					}
				}
				if cachedRawAv == "" && pID != 0 && globalDB != nil {
					if _, av, err := globalDB.GetContact(pID); err == nil && av != "" {
						cachedRawAv = av
					}
				}
				if cachedRawAv != "" {
					go SetBadgedRoomAvatar(ctx, as, chatID, cachedRawAv, title, respAlias.RoomID)
				}
			}

			if AppConfig.Bridge.Encryption.Default {
				_, errEnc := as.BotIntent().SendStateEvent(ctx, respAlias.RoomID, event.StateEncryption, "",
					&event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1})
				if errEnc != nil {
					log.Printf("[Portal Encrypt] Enable E2EE on room %s: %v", respAlias.RoomID, errEnc)
				} else {
					log.Printf("[Portal Encrypt] E2EE enabled on existing room %s (chatID=%d)", respAlias.RoomID, chatID)
				}
			}

			if isMaxSystemBotChatIDForUser(user, chatID) || chatType == "CHANNEL" || chatType == "BROADCAST" {
				ensureChannelPowerLevels(ctx, as, respAlias.RoomID, chatID)
				if chatID < 0 {
					chanGhost := getChannelGhostIntent(ctx, chatID, title, "")
					if chanGhost != nil {
						ensureGhostInRoom(ctx, chanGhost, respAlias.RoomID)
					}
				}
			} else {
				ensureUserModeratorInRoom(ctx, as, respAlias.RoomID, userMXID)
			}

			spaceID := resolveOrCreateSpaceForUser(ctx, as, user, false)
			if spaceID != "" {
				_, errSpace := as.BotIntent().SendStateEvent(ctx, spaceID, event.StateSpaceChild, string(respAlias.RoomID), map[string]interface{}{
					"via": []string{as.HomeserverDomain},
				})
				if errSpace == nil {
					log.Printf("[Space Child] Added room %s to Space %s", respAlias.RoomID, spaceID)
				}
			}

			return respAlias.RoomID
		}
	}

	roomTopic := topic
	if roomTopic == "" && user != nil {
		roomTopic = user.GetPortalTopic(chatID)
	}
	if roomTopic == "" {
		roomTopic = fmt.Sprintf("MAX Chat ID: %d", chatID)
	}

	var initialAvatarMXC string
	if AppConfig.Bridge.AvatarBadge {
		var rawAvatarURL string
		var partnerID int64
		if AppConfig.Sync.IsolateContacts {
			rawAvatarURL = user.privatePortalAvatar(chatID)
		} else if user != nil {
			user.mu.RLock()
			rawAvatarURL = user.PortalAvatars[chatID]
			if rawAvatarURL == "" && chatID < 0 {
				rawAvatarURL = user.PortalAvatars[-chatID]
			}
			if rawAvatarURL == "" {
				if mappedUID, ok := user.ChatToUserID.Load(chatID); ok {
					partnerID = mappedUID.(int64)
					rawAvatarURL = user.PortalAvatars[partnerID]
				} else if mappedUID, ok := chatToUserID.Load(chatID); ok {
					partnerID = mappedUID.(int64)
					rawAvatarURL = user.PortalAvatars[partnerID]
				}
			}
			if rawAvatarURL == "" && user.MaxViewerID != 0 && chatID > 0 {
				partnerID = user.MaxViewerID ^ chatID
				rawAvatarURL = user.PortalAvatars[partnerID]
			}
			user.mu.RUnlock()
		}
		if rawAvatarURL == "" && partnerID != 0 && globalDB != nil {
			if _, avURL, err := globalDB.GetContact(partnerID); err == nil && avURL != "" {
				rawAvatarURL = avURL
				if user != nil {
					user.mu.Lock()
					user.PortalAvatars[chatID] = rawAvatarURL
					user.PortalAvatars[partnerID] = rawAvatarURL
					user.mu.Unlock()
				}
			}
		}

		initialAvatarMXC = getOrGenerateBadgedAvatarMXC(ctx, as, chatID, rawAvatarURL, title)
	}

	if initialAvatarMXC == "" {
		var avatarURL string
		var partnerID int64
		if AppConfig.Sync.IsolateContacts {
			avatarURL = user.privatePortalAvatar(chatID)
		} else if user != nil {
			user.mu.RLock()
			avatarURL = user.PortalAvatars[chatID]
			if avatarURL == "" && chatID < 0 {
				avatarURL = user.PortalAvatars[-chatID]
			}
			if avatarURL == "" {
				if mappedUID, ok := user.ChatToUserID.Load(chatID); ok {
					partnerID = mappedUID.(int64)
					avatarURL = user.PortalAvatars[partnerID]
				} else if mappedUID, ok := chatToUserID.Load(chatID); ok {
					partnerID = mappedUID.(int64)
					avatarURL = user.PortalAvatars[partnerID]
				}
			}
			if avatarURL == "" && user.MaxViewerID != 0 && chatID > 0 {
				partnerID = user.MaxViewerID ^ chatID
				avatarURL = user.PortalAvatars[partnerID]
			}
			user.mu.RUnlock()
		}
		if avatarURL == "" && partnerID != 0 && globalDB != nil {
			if _, avURL, err := globalDB.GetContact(partnerID); err == nil && avURL != "" {
				avatarURL = avURL
			}
		}

		if isMaxSystemBotChatIDForUser(user, chatID) && GetBotAvatarMXC() != "" {
			initialAvatarMXC = GetBotAvatarMXC()
		} else if strings.HasPrefix(avatarURL, "mxc://") {
			initialAvatarMXC = avatarURL
		} else if strings.HasPrefix(avatarURL, "http://") || strings.HasPrefix(avatarURL, "https://") {
			respUp, errUp := as.BotIntent().UploadLink(ctx, avatarURL)
			if errUp == nil && respUp != nil && respUp.ContentURI.CUString() != "" {
				initialAvatarMXC = string(respUp.ContentURI.CUString())
				if user != nil {
					user.mu.Lock()
					if user.PortalBadgedAvatars == nil {
						user.PortalBadgedAvatars = make(map[int64]string)
					}
					user.PortalBadgedAvatars[chatID] = initialAvatarMXC
					user.mu.Unlock()
					user.SavePortal(chatID)
				}
			} else {
				log.Printf("[Portal Avatar Upload] Failed to upload initial avatar for chatID=%d: %v", chatID, errUp)
			}
		}
	}

	initialState := []*event.Event{
		{
			Type:     event.StateHistoryVisibility,
			StateKey: ptr(""),
			Content:  event.Content{Parsed: &event.HistoryVisibilityEventContent{HistoryVisibility: event.HistoryVisibilityShared}},
		},
	}
	if initialAvatarMXC != "" {
		initialState = append(initialState, &event.Event{
			Type:     event.StateRoomAvatar,
			StateKey: ptr(""),
			Content:  event.Content{Parsed: &event.RoomAvatarEventContent{URL: id.ContentURIString(initialAvatarMXC)}},
		})
	}
	initialState = append(initialState, initialEncryptionState()...)

	spaceID := resolveOrCreateSpaceForUser(ctx, as, user, false)
	if spaceID != "" {
		initialState = append(initialState, &event.Event{
			Type:     event.StateSpaceParent,
			StateKey: ptr(string(spaceID)),
			Content: event.Content{Parsed: &event.SpaceParentEventContent{
				Via:       []string{as.HomeserverDomain},
				Canonical: true,
			}},
		})
	}

	if aliasMXID != "" {
		initialState = append(initialState, &event.Event{
			Type:     event.StateCanonicalAlias,
			StateKey: ptr(""),
			Content:  event.Content{Parsed: &event.CanonicalAliasEventContent{Alias: aliasMXID}},
		})
	}

	isDirect := (chatType == "DIALOG" && chatID != 0 && !isMaxSystemBotChatIDForUser(user, chatID) && !isSavedMessagesChatIDForUser(user, chatID))

	var chanGhost *appservice.IntentAPI
	var directGhost *appservice.IntentAPI
	var initialInvites []id.UserID
	if chatID < 0 {
		chanGhost = getChannelGhostIntent(ctx, chatID, title, initialAvatarMXC)
		if chanGhost != nil {
			initialInvites = append(initialInvites, chanGhost.UserID)
		}
	} else if isDirect && !AppConfig.Bridge.Encryption.Require {
		partnerUID := chatID
		if user.MaxViewerID != 0 && chatID > 0 {
			xorID := user.MaxViewerID ^ chatID
			if xorID > 0 {
				partnerUID = xorID
			}
		}
		ghostMXID := getGhostMXID(partnerUID)
		directGhost = as.Intent(ghostMXID)
		if directGhost != nil {
			initialInvites = append(initialInvites, ghostMXID)
		}
	}

	// Synapse applies is_direct to invites included in createRoom.
	directInvite := isDirect && AppConfig.Sync.ManualPortals
	if directInvite {
		initialInvites = append(initialInvites, userMXID)
	}
	req := &mautrix.ReqCreateRoom{
		Name:          title,
		Topic:         roomTopic,
		RoomAliasName: aliasName,
		Visibility:    "private",
		IsDirect:      isDirect,
		InitialState:  initialState,
		Invite:        initialInvites,
	}

	userPL := 50
	eventsDefault := 0
	eventsMap := make(map[string]int)
	// Synapse rejects explicit power levels for the creator in v12 rooms.
	// Earlier rooms need an explicit bot entry when overriding the users map.
	if caps, err := as.BotClient().Capabilities(ctx); err == nil && caps != nil && caps.RoomVersions != nil {
		req.RoomVersion = id.RoomVersion(caps.RoomVersions.Default)
	}
	usersMap := initialPortalUsers(req.RoomVersion, as.BotMXID(), userMXID, userPL)
	// Restrict WebRTC/MatrixRTC call events to PL 100 so clients hide call buttons in bridged rooms.
	eventsMap["m.call.invite"] = 100
	eventsMap["m.call.candidates"] = 100
	eventsMap["m.call.answer"] = 100
	eventsMap["m.call.hangup"] = 100
	eventsMap["org.matrix.msc3401.call"] = 100
	eventsMap["org.matrix.msc3401.call.member"] = 100
	eventsMap["m.call.member"] = 100
	eventsMap["io.element.call.member"] = 100
	eventsMap["im.vector.modular.widgets"] = 100

	if chatType == "CHANNEL" || chatType == "BROADCAST" || isMaxSystemBotChatIDForUser(user, chatID) {
		eventsDefault = 50
		eventsMap["m.reaction"] = 0
		if chatID < 0 {
			chanGhostMXID := getChannelGhostMXID(chatID)
			usersMap[chanGhostMXID] = 100
		}
		canWrite := false
		if user != nil {
			user.mu.RLock()
			canWrite = user.PortalCanWrite[chatID]
			user.mu.RUnlock()
		}
		if !canWrite {
			userPL = 0
			usersMap[userMXID] = 0
		}
	}

	req.PowerLevelOverride = &event.PowerLevelsEventContent{
		EventsDefault: eventsDefault,
		Events:        eventsMap,
		Users:         usersMap,
	}

	createResp, err := as.BotIntent().CreateRoom(ctx, req)
	if err != nil {
		log.Printf("[Portal Error] Failed to create portal room: %v", err)
		return ""
	}

	// Link the room to the user's Space.
	if spaceID != "" {
		_, errSpace := as.BotIntent().SendStateEvent(ctx, spaceID, event.StateSpaceChild, string(createResp.RoomID), map[string]interface{}{
			"via":       []string{as.HomeserverDomain},
			"suggested": true,
		})
		if errSpace == nil {
			log.Printf("[Space Child Linked] Linked room %s to Space %s", createResp.RoomID, spaceID)
		}
	}

	// Persist portal links on the user profile and roomToChatID map.
	SetRoomChatIDMapping(createResp.RoomID, chatID)
	if !AppConfig.Sync.IsolateContacts && title != "" && title != fmt.Sprintf("MAX Chat %d", chatID) {
		contactNames.Store(chatID, title)
	}

	if user != nil {
		user.mu.Lock()
		user.PortalRooms[chatID] = createResp.RoomID
		if chatType != "" {
			user.PortalChatTypes[chatID] = chatType
		}
		if title != "" && title != fmt.Sprintf("MAX Chat %d", chatID) {
			user.PortalTitles[chatID] = title
		}
		if roomTopic != "" && !strings.HasPrefix(roomTopic, "MAX Chat ID:") {
			user.PortalTopics[chatID] = roomTopic
		}
		user.mu.Unlock()
		user.SavePortal(chatID)
		if isDirect {
			uGhost := user.encryptedPortalGhost(ctx, chatID, 0, createResp.RoomID, false)
			partnerUID := chatID
			if user.MaxViewerID != 0 && chatID > 0 {
				xorID := user.MaxViewerID ^ chatID
				if xorID > 0 {
					partnerUID = xorID
				}
			}
			ghostMXID := getGhostMXID(partnerUID)
			if uGhost != nil {
				ghostMXID = uGhost.UserID
			}
			ensureDirectRoomMapping(userMXID, ghostMXID, createResp.RoomID)
		}
	}

	// Complete ghost join (already invited via ReqCreateRoom).
	if chanGhost != nil {
		if err := chanGhost.EnsureJoined(ctx, createResp.RoomID); err != nil {
			log.Printf("[Ghost] EnsureJoined %s in %s: %v", chanGhost.UserID, createResp.RoomID, err)
		} else {
			membershipKey := string(chanGhost.UserID) + ":" + string(createResp.RoomID)
			ghostRoomMembership.Store(membershipKey, true)
		}
	}
	if directGhost != nil {
		if err := directGhost.EnsureJoined(ctx, createResp.RoomID); err != nil {
			log.Printf("[Ghost Direct Join ERROR] %s in %s: %v", directGhost.UserID, createResp.RoomID, err)
		} else {
			membershipKey := string(directGhost.UserID) + ":" + string(createResp.RoomID)
			ghostRoomMembership.Store(membershipKey, true)
		}
	}

	if !directInvite {
		_, err = as.BotIntent().InviteUser(ctx, createResp.RoomID, &mautrix.ReqInviteUser{UserID: userMXID})
		if err != nil {
			log.Printf("[Portal Error] Failed to invite user %s to room %s: %v", userMXID, createResp.RoomID, err)
		}
	}

	log.Printf("[Portal Room Created] Room ID: %s for MAX ChatID=%d (%s) User=%s", createResp.RoomID, chatID, title, userMXID)
	return createResp.RoomID
}

var (
	roomTitleCache  sync.Map
	roomAvatarCache sync.Map
)

func setRoomTitleAvatarAndTopic(ctx context.Context, roomID id.RoomID, title string, avatarURL string, topic string) {
	if roomID == "" {
		return
	}
	chatID := GetChatIDForRoom(roomID)
	u := findUserByRoomID(roomID)
	if u == nil && globalDB != nil {
		if portal, err := globalDB.GetPortalByRoomID(roomID); err == nil && portal != nil && portal.ReceiverMXID != "" {
			if globalUserManager != nil {
				u = globalUserManager.GetUserByMXID(id.UserID(portal.ReceiverMXID), false)
			}
		}
	}
	if u == nil {
		log.Printf("[setRoomTitleAvatarAndTopic] Owner user not found for room %s, skipping title/topic mutation", roomID)
		return
	}
	var oldTitle, oldTopic string
	oldTitle = u.GetPortalTitle(chatID)
	oldTopic = u.GetPortalTopic(chatID)

	if title != "" && title != oldTitle && !strings.HasPrefix(title, "Пользователь ") && !strings.HasPrefix(title, "Чат ") {
		u.mu.Lock()
		u.PortalTitles[chatID] = title
		u.mu.Unlock()
		u.SavePortal(chatID)

		_, err := as.BotIntent().SendStateEvent(ctx, roomID, event.StateRoomName, "", map[string]interface{}{
			"name": title,
		})
		if err != nil {
			log.Printf("[Room Rename] %s -> %q: %v", roomID, title, err)
		} else {
			log.Printf("[Room Rename] %s -> %q", roomID, title)
		}
	}

	if topic != "" && topic != oldTopic {
		if u != nil {
			u.mu.Lock()
			u.PortalTopics[chatID] = topic
			u.mu.Unlock()
			u.SavePortal(chatID)
		}

		_, errTopic := as.BotIntent().SendStateEvent(ctx, roomID, event.StateTopic, "", map[string]interface{}{
			"topic": topic,
		})
		if errTopic == nil {
			log.Printf("[Room Topic] %s -> %q", roomID, topic)
		} else {
			log.Printf("[Room Topic State] %s: %v", roomID, errTopic)
		}
	}

	if AppConfig.Bridge.AvatarBadge {
		go SetBadgedRoomAvatar(ctx, as, chatID, avatarURL, title, roomID)
	} else if avatarURL != "" {
		if prevAv, loaded := roomAvatarCache.Load(roomID); !loaded || prevAv.(string) != avatarURL {
			roomAvatarCache.Store(roomID, avatarURL)
			if u != nil {
				u.mu.Lock()
				u.PortalAvatars[chatID] = avatarURL
				u.mu.Unlock()
				u.SavePortal(chatID)
			}

			go func(rID id.RoomID, av string) {
				resp, err := as.BotIntent().UploadLink(ctx, av)
				if err == nil && resp != nil && resp.ContentURI.CUString() != "" {
					mxcStr := resp.ContentURI.CUString()
					_, errAvatar := as.BotIntent().SendStateEvent(ctx, rID, event.StateRoomAvatar, "", map[string]interface{}{
						"url": mxcStr,
					})
					if errAvatar == nil {
						log.Printf("[Room Avatar] %s -> %s", rID, mxcStr)
					} else {
						log.Printf("[Room Avatar State] %s: %v", rID, errAvatar)
					}
				} else {
					log.Printf("[Room Avatar Upload] %s (%s): %v", rID, av, err)
				}
			}(roomID, avatarURL)
		}
	}
}

// ensureChannelPowerLevels configures read-only channel power levels:
// channel ghost and bridge bot have PL 100, m.reaction requires PL 0, and regular messages require PL 50.
func ensureChannelPowerLevels(ctx context.Context, as *appservice.AppService, roomID id.RoomID, chatID int64) {
	if roomID == "" || chatID >= 0 || as == nil {
		return
	}
	chanGhostMXID := getChannelGhostMXID(chatID)
	var pl event.PowerLevelsEventContent
	err := as.BotIntent().StateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
	if err != nil {
		log.Printf("[Channel PowerLevels Error] Failed to get power levels for room %s: %v", roomID, err)
		return
	}
	if pl.Users == nil {
		pl.Users = make(map[id.UserID]int)
	}
	needsUpdate := false
	if pl.Users[chanGhostMXID] != 100 {
		pl.Users[chanGhostMXID] = 100
		needsUpdate = true
	}
	if pl.Events == nil {
		pl.Events = make(map[string]int)
	}
	if pl.Events["m.reaction"] != 0 {
		pl.Events["m.reaction"] = 0
		needsUpdate = true
	}
	if pl.EventsDefault != 50 {
		pl.EventsDefault = 50
		needsUpdate = true
	}
	if needsUpdate {
		_, err = as.BotIntent().SendStateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
		if err != nil {
			log.Printf("[Channel PowerLevels Error] Failed to update power levels for room %s: %v", roomID, err)
		} else {
			log.Printf("[Channel PowerLevels Updated] Channel ghost %s and Bot granted PL 100, reactions PL 0 in room %s", chanGhostMXID, roomID)
		}
	}
}

// disableCallsInRoom restricts call event power levels so Matrix clients hide call buttons.
func disableCallsInRoom(ctx context.Context, roomID id.RoomID, userMXID id.UserID) {
	if roomID == "" || as == nil {
		return
	}
	// Manual portals use bot-owned rooms. Never impersonate the owner
	// or change permissions in a user-created DM.
	if AppConfig.Sync.ManualPortals {
		userMXID = ""
	}
	var pl event.PowerLevelsEventContent
	intent := as.BotIntent()
	if userMXID != "" {
		intent = as.Intent(userMXID)
	}
	err := intent.StateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
	if err != nil {
		err = as.BotIntent().StateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
		if err != nil {
			return
		}
	}
	if AppConfig.Sync.ManualPortals && pl.GetUserLevel(as.BotMXID()) < 100 {
		return
	}
	modified := false
	if pl.Users == nil {
		pl.Users = make(map[id.UserID]int)
	}
	botMXID := as.BotMXID()
	// Cap human members at PL 50 (moderator) so they can pin messages and edit room metadata,
	// while call events stay restricted to PL 100 (hiding audio/video call buttons in Element/Element X).
	for uID, level := range pl.Users {
		if uID != botMXID && level > 50 {
			pl.Users[uID] = 50
			modified = true
		}
	}
	if pl.Events == nil {
		pl.Events = make(map[string]int)
	}
	callEvents := []string{
		"m.call.invite",
		"m.call.candidates",
		"m.call.answer",
		"m.call.hangup",
		"org.matrix.msc3401.call",
		"org.matrix.msc3401.call.member",
		"m.call.member",
		"io.element.call.member",
		"im.vector.modular.widgets",
	}
	for _, ev := range callEvents {
		if pl.Events[ev] < 100 {
			pl.Events[ev] = 100
			modified = true
		}
	}
	if modified {
		var errSend error
		if userMXID != "" {
			userIntent := as.Intent(userMXID)
			_, errSend = userIntent.SendStateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
		}
		if errSend != nil || userMXID == "" {
			_, errSend = as.BotIntent().SendStateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
		}
		if !AppConfig.Sync.ManualPortals && errSend != nil && strings.Contains(errSend.Error(), "permission to remove ops level equal to your own") {
			// Matrix forbids a PL 100 user from demoting another PL 100 user; self-demote via AppService intent.
			for uID, level := range pl.Users {
				if uID != botMXID && level <= 50 {
					userIntent := as.Intent(uID)
					_, errSend = userIntent.SendStateEvent(ctx, roomID, event.StatePowerLevels, "", &pl)
					if errSend == nil {
						break
					}
				}
			}
		}
		if errSend == nil {
			log.Printf("[Room Calls Disabled] Disabled audio/video calls (PL 100) in room %s", roomID)
		} else {
			log.Printf("[Room Calls Warning] Failed to disable calls in %s: %v", roomID, errSend)
		}
	}
}

var (
	synapseDBPool *sql.DB
	synapseDBOnce sync.Once
)

func getSynapseDB() *sql.DB {
	// Manual deployments have a separate database and no permission to
	// edit homeserver account data. Never derive a Synapse DSN from ours.
	if AppConfig.Sync.ManualPortals {
		return nil
	}
	synapseDBOnce.Do(func() {
		uri := AppConfig.Bridge.Database
		if !strings.Contains(uri, "postgres") {
			return
		}
		synapseURI := strings.Replace(uri, "/mautrix_max_db", "/synapse_db", 1)
		db, err := sql.Open("postgres", synapseURI)
		if err != nil {
			log.Printf("[Direct Room] Failed to connect to synapse_db: %v", err)
			return
		}
		db.SetMaxOpenConns(5)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(5 * time.Minute)
		synapseDBPool = db
	})
	return synapseDBPool
}

func ensureDirectRoomMapping(userMXID, ghostMXID id.UserID, roomID id.RoomID) {
	if userMXID == "" || ghostMXID == "" || roomID == "" {
		return
	}
	sdb := getSynapseDB()
	if sdb == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var contentStr string
		err := sdb.QueryRowContext(ctx, "SELECT content FROM account_data WHERE user_id = $1 AND account_data_type = 'm.direct'", string(userMXID)).Scan(&contentStr)

		directMap := make(map[string][]string)
		if err == nil && contentStr != "" {
			_ = json.Unmarshal([]byte(contentStr), &directMap)
		}

		ghostStr := string(ghostMXID)
		roomStr := string(roomID)

		rooms := directMap[ghostStr]
		alreadyPresent := false
		for _, r := range rooms {
			if r == roomStr {
				alreadyPresent = true
				break
			}
		}
		if alreadyPresent {
			return
		}

		directMap[ghostStr] = []string{roomStr}
		newBytes, errMarshal := json.Marshal(directMap)
		if errMarshal != nil {
			return
		}

		if err == sql.ErrNoRows || contentStr == "" {
			_, _ = sdb.ExecContext(ctx, "INSERT INTO account_data (user_id, account_data_type, stream_id, content) VALUES ($1, 'm.direct', nextval('account_data_sequence'), $2)", string(userMXID), string(newBytes))
		} else {
			_, _ = sdb.ExecContext(ctx, "UPDATE account_data SET content = $1, stream_id = nextval('account_data_sequence') WHERE user_id = $2 AND account_data_type = 'm.direct'", string(newBytes), string(userMXID))
		}
		log.Printf("[Direct Room] Registered DM mapping: User=%s, Ghost=%s, Room=%s", userMXID, ghostMXID, roomID)
	}()
}

func removeDirectRoomMapping(userMXID id.UserID, roomID id.RoomID) {
	if userMXID == "" || roomID == "" {
		return
	}
	sdb := getSynapseDB()
	if sdb == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var contentStr string
		err := sdb.QueryRowContext(ctx, "SELECT content FROM account_data WHERE user_id = $1 AND account_data_type = 'm.direct'", string(userMXID)).Scan(&contentStr)
		if err != nil || contentStr == "" {
			return
		}

		directMap := make(map[string][]string)
		if errUnmarshal := json.Unmarshal([]byte(contentStr), &directMap); errUnmarshal != nil {
			return
		}

		roomStr := string(roomID)
		changed := false
		for ghostStr, rooms := range directMap {
			var newRooms []string
			for _, r := range rooms {
				if r == roomStr {
					changed = true
				} else {
					newRooms = append(newRooms, r)
				}
			}
			if len(newRooms) == 0 {
				delete(directMap, ghostStr)
			} else {
				directMap[ghostStr] = newRooms
			}
		}

		if !changed {
			return
		}

		newBytes, errMarshal := json.Marshal(directMap)
		if errMarshal != nil {
			return
		}

		_, _ = sdb.ExecContext(ctx, "UPDATE account_data SET content = $1, stream_id = nextval('account_data_sequence') WHERE user_id = $2 AND account_data_type = 'm.direct'", string(newBytes), string(userMXID))
		log.Printf("[Direct Room] Removed DM mapping for room %s (User=%s)", roomID, userMXID)
	}()
}

func syncAllDirectPortals(u *User, portalMap map[int64]id.RoomID) {
	if u == nil || u.MXID == "" || len(portalMap) == 0 {
		return
	}
	sdb := getSynapseDB()
	if sdb == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var contentStr string
		err := sdb.QueryRowContext(ctx, "SELECT content FROM account_data WHERE user_id = $1 AND account_data_type = 'm.direct'", string(u.MXID)).Scan(&contentStr)

		directMap := make(map[string][]string)
		if err == nil && contentStr != "" {
			_ = json.Unmarshal([]byte(contentStr), &directMap)
		}

		changed := false
		for cid, rid := range portalMap {
			if isSavedMessagesChatIDForUser(u, cid) {
				roomStr := string(rid)
				for ghostStr, rooms := range directMap {
					var newRooms []string
					for _, r := range rooms {
						if r != roomStr {
							newRooms = append(newRooms, r)
						} else {
							changed = true
						}
					}
					if len(newRooms) == 0 {
						delete(directMap, ghostStr)
					} else {
						directMap[ghostStr] = newRooms
					}
				}
				continue
			}
			if cid <= 0 || rid == "" || isMaxSystemBotChatIDForUser(u, cid) {
				continue
			}
			partnerUID := cid
			if u.MaxViewerID != 0 && cid > 0 {
				xorID := u.MaxViewerID ^ cid
				if xorID > 0 {
					partnerUID = xorID
				}
			}
			ghostStr := string(getGhostMXID(partnerUID))
			roomStr := string(rid)

			existing := directMap[ghostStr]
			found := false
			for _, r := range existing {
				if r == roomStr {
					found = true
					break
				}
			}
			if !found {
				directMap[ghostStr] = []string{roomStr}
				changed = true
			}
		}

		if u.ControlRoomID != "" {
			botStr := string(as.BotMXID())
			ctrlStr := string(u.ControlRoomID)
			existing := directMap[botStr]
			if len(existing) != 1 || existing[0] != ctrlStr {
				directMap[botStr] = []string{ctrlStr}
				changed = true
			}
		}

		if !changed {
			return
		}

		newBytes, errMarshal := json.Marshal(directMap)
		if errMarshal != nil {
			return
		}

		if err == sql.ErrNoRows || contentStr == "" {
			_, _ = sdb.ExecContext(ctx, "INSERT INTO account_data (user_id, account_data_type, stream_id, content) VALUES ($1, 'm.direct', nextval('account_data_sequence'), $2)", string(u.MXID), string(newBytes))
		} else {
			_, _ = sdb.ExecContext(ctx, "UPDATE account_data SET content = $1, stream_id = nextval('account_data_sequence') WHERE user_id = $2 AND account_data_type = 'm.direct'", string(newBytes), string(u.MXID))
		}
		log.Printf("[Direct Room] Synced all DM mappings for user %s", u.MXID)
	}()
}

// checkAndUpdatePortalAvatar updates a portal room's badged avatar if the contact's avatar changed or became available.
func checkAndUpdatePortalAvatar(ctx context.Context, as *appservice.AppService, u *User, chatID, partnerID int64, title string, roomID id.RoomID) {
	if roomID == "" || chatID <= 0 {
		return
	}
	if isSavedMessagesChatIDForUser(u, chatID) {
		return
	}
	if partnerID == 0 {
		partnerID = resolveTargetUserID(u, chatID)
	}
	if partnerID <= 0 {
		return
	}

	var realAvatar string
	if AppConfig.Sync.IsolateContacts {
		realAvatar = u.privatePortalAvatar(chatID)
		if realAvatar == "" {
			return
		}
	} else if av, ok := ghostAvatars.Load(partnerID); ok && av != nil {
		if avStr, okStr := av.(string); okStr && avStr != "" {
			realAvatar = avStr
		}
	}
	if realAvatar == "" && u != nil {
		realAvatar = u.GetPortalAvatar(partnerID)
	}
	if realAvatar == "" && globalDB != nil {
		if _, dbAv, err := globalDB.GetContact(partnerID); err == nil && dbAv != "" {
			realAvatar = dbAv
		}
	}
	if realAvatar == "" && u != nil {
		realAvatar = u.GetPortalAvatar(chatID)
	}
	if realAvatar == "" && globalDB != nil {
		if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil && p.Avatar != "" {
			realAvatar = p.Avatar
		}
	}

	if realAvatar == "" {
		return
	}

	var curRawAvatar, curBadgedAvatar string
	if u != nil {
		curRawAvatar = u.GetPortalAvatar(chatID)
		u.mu.RLock()
		if u.PortalBadgedAvatars != nil {
			curBadgedAvatar = u.PortalBadgedAvatars[chatID]
		}
		u.mu.RUnlock()
	}
	if globalDB != nil {
		if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil {
			if curRawAvatar == "" {
				curRawAvatar = p.Avatar
			}
			if curBadgedAvatar == "" {
				curBadgedAvatar = p.BadgedAvatar
			}
		}
	}

	cleanReal := normalizeAvatarURL(realAvatar)
	cleanCur := normalizeAvatarURL(curRawAvatar)

	needUpdate := cleanCur == "" || cleanReal != cleanCur || curBadgedAvatar == ""

	if needUpdate {
		log.Printf("[Auto Avatar Upgrade] Checking room %s avatar for chatID=%d (partner=%d): curRaw=%q, curBadged=%q -> newRaw=%q", roomID, chatID, partnerID, curRawAvatar, curBadgedAvatar, realAvatar)
		if title == "" {
			title = getContactTitle(partnerID)
		}
		if AppConfig.Bridge.AvatarBadge {
			SetBadgedRoomAvatar(ctx, as, chatID, realAvatar, title, roomID)
		} else {
			if u != nil {
				u.mu.Lock()
				u.PortalAvatars[chatID] = realAvatar
				if partnerID != 0 && !AppConfig.Sync.IsolateContacts {
					u.PortalAvatars[partnerID] = realAvatar
				}
				u.mu.Unlock()
				u.SavePortal(chatID)
			}
			if globalDB != nil {
				if p, err := globalDB.GetPortalByRoomID(roomID); err == nil && p != nil {
					p.Avatar = realAvatar
					_ = globalDB.SavePortal(p)
				}
			}
			setRoomTitleAvatarAndTopic(ctx, roomID, title, realAvatar, "")
		}
	}
}

// SyncUserPortalsBadgedAvatars refreshes badged room avatars for all portals belonging to u.
func SyncUserPortalsBadgedAvatars(ctx context.Context, u *User) {
	if u == nil || as == nil {
		return
	}
	u.mu.RLock()
	portals := make(map[int64]id.RoomID, len(u.PortalRooms))
	titles := make(map[int64]string, len(u.PortalTitles))
	for cid, rid := range u.PortalRooms {
		if cid > 0 && rid != "" {
			portals[cid] = rid
			titles[cid] = u.PortalTitles[cid]
		}
	}
	u.mu.RUnlock()

	for cid, rid := range portals {
		if isSavedMessagesChatIDForUser(u, cid) {
			continue
		}
		partnerID := resolveTargetUserID(u, cid)
		if partnerID <= 0 {
			continue
		}
		checkAndUpdatePortalAvatar(ctx, as, u, cid, partnerID, titles[cid], rid)
	}
}

// SyncAllPortalsBadgedAvatars refreshes badged room avatars across all registered users.
func SyncAllPortalsBadgedAvatars(ctx context.Context) {
	if globalDB == nil || as == nil {
		return
	}
	allPortals, err := globalDB.GetAllPortals()
	if err != nil || len(allPortals) == 0 {
		return
	}

	for _, p := range allPortals {
		if p == nil || p.RoomID == "" || p.ChatID <= 0 {
			continue
		}
		var targetUser *User
		if globalUserManager != nil && p.ReceiverMXID != "" {
			targetUser = globalUserManager.GetUserByMXID(id.UserID(p.ReceiverMXID), false)
		}
		if isSavedMessagesChatIDForUser(targetUser, p.ChatID) {
			continue
		}
		partnerID := resolveTargetUserID(targetUser, p.ChatID)
		if partnerID <= 0 {
			continue
		}
		checkAndUpdatePortalAvatar(ctx, as, targetUser, p.ChatID, partnerID, p.Title, id.RoomID(p.RoomID))
	}
}

func initialPortalUsers(version id.RoomVersion, bot, owner id.UserID, ownerLevel int) map[id.UserID]int {
	users := map[id.UserID]int{owner: ownerLevel}
	if version == "" || !version.PrivilegedRoomCreators() {
		users[bot] = 100
	}
	return users
}

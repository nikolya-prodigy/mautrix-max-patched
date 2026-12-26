package bridge

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type portalSender struct {
	room  id.RoomID
	ghost id.UserID
}

type portalProfile struct {
	owner  id.UserID
	name   string
	avatar id.ContentURIString
}

var senderProfiles = cache.NewTTLCache[portalSender, portalProfile](20000, time.Hour)
var senderSetupLocks sync.Map

// Select identities only from an active portal owned by this login. The chat
// list, passive events and history must not reserve new group senders.
func (u *User) encryptedPortalGhost(ctx context.Context, cid, uid int64, room id.RoomID, live bool) *appservice.IntentAPI {
	if !AppConfig.Sync.EncryptedGhosts || !AppConfig.Bridge.Encryption.Require || u == nil || u.DB == nil || room == "" || as == nil || as.BotClient().Crypto == nil {
		return nil
	}
	u.mu.RLock()
	viewer, kind := u.MaxViewerID, u.PortalChatTypes[cid]
	active := u.IsAuthed && viewer > 0 && !u.PortalIgnored[cid] && u.PortalRooms[cid] == room
	title, avatar := u.PortalTitles[cid], u.PortalBadgedAvatars[cid]
	client := u.MaxClient
	u.mu.RUnlock()
	if !active || cid == 0 || cid == viewer || uid == viewer || uid == MaxSystemBotUserID {
		return nil
	}
	dm := cid > 0 && kind == "DIALOG"
	if dm {
		peer := u.dialogPeer(cid, viewer)
		if uid != 0 && uid != peer {
			return nil
		}
		uid = peer
		if uid <= 0 || uid == viewer || uid == MaxSystemBotUserID {
			return nil
		}
	} else if cid >= 0 || (kind != "GROUP" && kind != "CHAT") || uid <= 0 || AppConfig.Sync.GroupSenderLimit == nil {
		return nil
	}
	key := portalSender{room, getGhostMXID(uid)}
	unlock := acquireKeyedMutex(&senderSetupLocks, string(room))
	defer unlock()
	previous, known := senderProfiles.Load(key)
	if !dm {
		if !live && !known {
			return nil
		}
		allowed, full := u.claimGroupSender(ctx, cid, uid, room)
		if !allowed {
			return nil
		}
		if full > 0 {
			defer u.notifySenderLimit(ctx, cid, full)
		}
	}
	profile := portalProfile{owner: u.MXID, name: u.privateContact(uid).name}
	if dm {
		if missingChatTitle(profile.name) {
			profile.name = title
		}
		if strings.HasPrefix(avatar, "mxc://") {
			profile.avatar = id.ContentURIString(avatar)
		}
	}
	if missingChatTitle(profile.name) {
		profile.name = fmt.Sprintf("MAX %d", uid)
	}
	if known && previous == profile {
		if ghost := cachedGhost(uid); ghost != nil {
			return ghost
		}
	}
	// Check the encrypted room and its human membership before any registration
	// or publication of an address-book alias.
	if owner, err := requiredRoomRecipient(ctx, room); err != nil || owner != u.MXID {
		return nil
	}
	if !dm && !known && u.privateContact(uid).name == "" && client != nil && client.IsConnected() {
		lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
		contacts, err := client.LookupContacts(lookup, []int64{uid})
		cancel()
		if err == nil {
			for _, contact := range contacts {
				if parseMaxInt64(contact["id"]) != uid {
					continue
				}
				if name := extractContactDisplayName(contact); !missingChatTitle(name) {
					u.mu.Lock()
					if u.MaxViewerID == viewer && u.MaxClient == client && u.IsAuthed {
						info := u.privateContact(uid)
						if info.name == "" {
							info.name = name
							u.privateContacts.Store(uid, info)
						}
						profile.name = info.name
					}
					u.mu.Unlock()
				}
			}
		}
	}
	u.mu.RLock()
	active = u.IsAuthed && viewer == u.MaxViewerID && !u.PortalIgnored[cid] && u.PortalRooms[cid] == room
	u.mu.RUnlock()
	if !active {
		return nil
	}
	ghost := getGhostIntent(ctx, uid)
	if ghost == nil {
		return nil
	}
	if !as.StateStore.IsInRoom(ctx, room, ghost.UserID) {
		ensureGhostInRoom(ctx, ghost, room)
		if !as.StateStore.IsInRoom(ctx, room, ghost.UserID) {
			return nil
		}
	} else if AppConfig.Sync.TrackGhostUsage && !known {
		u.DB.recordGhostJoin(uid, room)
	}
	// Never write a private address-book name to the global Matrix profile.
	member, err := as.StateStore.TryGetMember(ctx, room, ghost.UserID)
	if err != nil || member == nil || member.Displayname != profile.name || member.AvatarURL != profile.avatar {
		content := event.MemberEventContent{Membership: event.MembershipJoin, Displayname: profile.name, AvatarURL: profile.avatar}
		if _, err = ghost.SendStateEvent(ctx, room, event.StateMember, string(ghost.UserID), &content); err != nil {
			log.Printf("[Ghost profile] Room profile update failed (%T)", err)
			return nil
		}
	}
	senderProfiles.Store(key, profile)
	return ghost
}

// As in mautrix bridgev2, the bridge device encrypts and the ghost sends.
// Never use a human intent, an unrelated ghost, or a stale room binding.
func encryptedSender(room id.RoomID, owner id.UserID, intent *appservice.IntentAPI) *appservice.IntentAPI {
	if AppConfig.Sync.EncryptedGhosts && intent != nil {
		if p, ok := senderProfiles.Load(portalSender{room, intent.UserID}); ok && p.owner == owner {
			return intent
		}
	}
	return as.BotIntent()
}

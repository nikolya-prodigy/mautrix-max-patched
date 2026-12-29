package bridge

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type portalSender struct {
	room  id.RoomID
	ghost id.UserID
}

type portalProfile struct {
	direct      bool
	owner       id.UserID
	name        string
	avatar      id.ContentURIString
	photoSource string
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
	info := u.privateContact(uid)
	profile := portalProfile{owner: u.MXID, name: info.name, direct: dm}
	if !dm {
		profile.photoSource = computeAvatarHash([]byte(info.avatarURL))
		if known && previous.owner == u.MXID {
			profile.avatar = previous.avatar
		}
	}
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
	member, err := as.StateStore.TryGetMember(ctx, room, key.ghost)
	if err != nil {
		return nil
	}
	joined := member != nil && member.Membership == event.MembershipJoin
	if !dm {
		if !known {
			info = u.groupContact(ctx, uid, viewer)
		}
		if !missingChatTitle(info.name) {
			profile.name = info.name
		} else if joined && member.Displayname != "" {
			profile.name = member.Displayname
		}
		profile.photoSource = computeAvatarHash([]byte(info.avatarURL))
		if joined && member.AvatarURL != "" {
			profile.avatar = member.AvatarURL
		}
		if profile.avatar == "" || (known && previous.photoSource != profile.photoSource) {
			if photo := uploadSenderPhoto(ctx, info.avatarURL); photo != "" {
				profile.avatar = photo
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
	if !joined {
		if isSelfGhostForRoom(ghost.UserID, room) {
			return nil
		}
		if member == nil || member.Membership != event.MembershipInvite {
			if _, err = as.BotIntent().InviteUser(ctx, room, &mautrix.ReqInviteUser{UserID: ghost.UserID}); err != nil {
				return nil
			}
		}
	}
	// The join itself carries the room-specific profile, so clients need no
	// separate rename. Never set address-book details on the global account.
	if !joined || member.Displayname != profile.name || member.AvatarURL != profile.avatar {
		content := event.MemberEventContent{Membership: event.MembershipJoin, Displayname: profile.name, AvatarURL: profile.avatar}
		if _, err = ghost.SendStateEvent(ctx, room, event.StateMember, string(ghost.UserID), &content); err != nil {
			log.Printf("[Ghost profile] Room membership update failed (%T)", err)
			return nil
		}
	}
	if !joined {
		ghostRoomMembership.Store(string(ghost.UserID)+":"+string(room), true)
	}
	if AppConfig.Sync.TrackGhostUsage && (!known || !joined) {
		u.DB.recordGhostJoin(uid, room)
	}
	senderProfiles.Store(key, profile)
	return ghost
}

// Select the sender independently of which device will encrypt the event.
// Never use a human intent, an unrelated ghost, or a stale room binding.
func encryptedSender(room id.RoomID, owner id.UserID, intent *appservice.IntentAPI) *appservice.IntentAPI {
	if AppConfig.Sync.EncryptedGhosts && intent != nil {
		if p, ok := senderProfiles.Load(portalSender{room, intent.UserID}); ok && p.owner == owner {
			return intent
		}
	}
	return as.BotIntent()
}

// Lookup exactly the approved author, even when only their name was cached.
func (u *User) groupContact(ctx context.Context, uid, viewer int64) contactResolvedInfo {
	u.mu.RLock()
	info, client := u.privateContact(uid), u.MaxClient
	active := u.MaxViewerID == viewer && u.IsAuthed
	u.mu.RUnlock()
	if !active {
		return contactResolvedInfo{}
	}
	if (info.name != "" && info.avatarURL != "") || client == nil || !client.IsConnected() {
		return info
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	contacts, err := client.LookupContacts(lookup, []int64{uid})
	if err != nil {
		return info
	}
	for _, contact := range contacts {
		if parseMaxInt64(contact["id"]) != uid {
			continue
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.MaxViewerID != viewer || u.MaxClient != client || !u.IsAuthed {
			return contactResolvedInfo{}
		}
		info = u.privateContact(uid)
		if name := extractContactDisplayName(contact); missingChatTitle(info.name) && !missingChatTitle(name) {
			info.name = name
		}
		if info.avatarURL == "" {
			info.avatarURL = extractContactAvatarURL(contact)
		}
		u.privateContacts.Store(uid, info)
		break
	}
	return info
}

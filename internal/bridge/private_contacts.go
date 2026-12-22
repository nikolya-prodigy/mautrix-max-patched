package bridge

import (
	"context"
	"time"
)

// A MAX address book can include owner-defined names and private avatar URLs.
// Never use them for the shared Matrix account or another user's resolution.
func (u *User) privateContact(uid int64) contactResolvedInfo {
	if u == nil || uid <= 0 {
		return contactResolvedInfo{}
	}
	value, _ := u.privateContacts.Load(uid)
	info, _ := value.(contactResolvedInfo)
	return info
}

func (u *User) rememberPrivateContact(uid int64, name, avatar string) {
	if u == nil || uid <= 0 || (name == "" && avatar == "") {
		return
	}
	u.mu.Lock()
	info := u.privateContact(uid)
	if name != "" {
		info.name = name
	}
	if avatar != "" {
		info.avatarURL = avatar
	}
	u.privateContacts.Store(uid, info)
	cid := u.MaxViewerID ^ uid
	_, known := u.PortalTitles[cid]
	update := known && u.MaxViewerID > 0 && cid > 0 && u.PortalChatTypes[cid] == "DIALOG" &&
		((name != "" && u.PortalTitles[cid] != name) || (avatar != "" && u.PortalAvatars[cid] != avatar))
	if update {
		if name != "" {
			u.PortalTitles[cid] = name
		}
		if avatar != "" {
			u.PortalAvatars[cid] = avatar
		}
	}
	u.mu.Unlock()
	if update {
		u.SavePortal(cid)
	}
}

func (u *User) resolvePrivateContacts(ctx context.Context, ids []int64) map[int64]contactResolvedInfo {
	result := make(map[int64]contactResolvedInfo)
	if u == nil {
		return result
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var missing []int64
	for _, uid := range ids {
		if _, ok := result[uid]; ok || uid <= 0 {
			continue
		}
		info := u.privateContact(uid)
		result[uid] = info
		if info.name == "" {
			missing = append(missing, uid)
		}
	}
	if len(missing) == 0 {
		return result
	}
	u.mu.RLock()
	client := u.MaxClient
	u.mu.RUnlock()
	if client == nil || !client.IsConnected() {
		return result
	}
	for len(missing) > 0 {
		n := min(50, len(missing))
		sub, cancel := context.WithTimeout(ctx, 4*time.Second)
		contacts, err := client.GetContacts(sub, missing[:n])
		cancel()
		if err != nil {
			break
		}
		for _, c := range contacts {
			uid := parseMaxInt64(c["id"])
			if _, wanted := result[uid]; !wanted {
				continue
			}
			u.rememberPrivateContact(uid, extractContactDisplayName(c), extractContactAvatarURL(c))
			result[uid] = u.privateContact(uid)
		}
		missing = missing[n:]
	}
	return result
}

func (u *User) privateDialogContact(cid int64) contactResolvedInfo {
	if u == nil || cid <= 0 {
		return contactResolvedInfo{}
	}
	u.mu.RLock()
	viewer := u.MaxViewerID
	u.mu.RUnlock()
	if viewer <= 0 || viewer == cid {
		return contactResolvedInfo{}
	}
	return u.privateContact(u.dialogPeer(cid, viewer))
}

func (u *User) privatePortalAvatar(cid int64) string {
	if u == nil {
		return ""
	}
	if info := u.privateDialogContact(cid); info.avatarURL != "" {
		return info.avatarURL
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.PortalAvatars[cid]
}

package bridge

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"log"
	"net/http"
	"time"

	"golang.org/x/image/draw"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// These are per-login contact photos. Never put a MAX URL, an access
// parameter or a private contact alias on a shared Matrix profile.
var senderPhotoClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func senderPhoto(ctx context.Context, client *http.Client, source string) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.Host != "i.oneme.ru" || req.URL.User != nil {
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	const maxBytes = 4 << 20
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 8<<20 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	// Re-encode without metadata. Bound upload size even for full-size originals.
	size := min(256, cfg.Width, cfg.Height)
	side := min(cfg.Width, cfg.Height)
	x, y := (cfg.Width-side)/2, (cfg.Height-side)/2
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, image.Rect(x, y, x+side, y+side), draw.Src, nil)
	var buf bytes.Buffer
	if png.Encode(&buf, dst) != nil {
		return nil
	}
	return buf.Bytes()
}

func uploadSenderPhoto(ctx context.Context, source string) id.ContentURIString {
	if source == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	data := senderPhoto(ctx, senderPhotoClient, source)
	if len(data) == 0 {
		return ""
	}
	res, err := as.BotIntent().UploadBytes(ctx, data, "image/png")
	if err != nil || res == nil || res.ContentURI.IsEmpty() {
		return ""
	}
	return res.ContentURI.CUString()
}

// Upgrade only previously reserved, joined senders. Do not enumerate MAX
// group members, reserve slots, register users or bring back departed users.
func (u *User) refreshJoinedGroupSenders(ctx context.Context) {
	if !AppConfig.Sync.EncryptedGhosts || !AppConfig.Bridge.Encryption.Require || AppConfig.Sync.GroupSenderLimit == nil || u.DB == nil || as == nil || as.BotClient().Crypto == nil {
		return
	}
	u.mu.RLock()
	viewer, client, authed := u.MaxViewerID, u.MaxClient, u.IsAuthed
	u.mu.RUnlock()
	if !authed || viewer <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := u.DB.db.QueryContext(ctx, `SELECT s.chat_id,s.user_id,p.room_id FROM max_group_senders s
 JOIN portals p USING(receiver_mxid,chat_id)
 JOIN max_ghost_refs r USING(receiver_mxid,chat_id,user_id,room_id)
 WHERE s.receiver_mxid=$1 AND s.chat_id<0 AND r.kind='join' AND NOT p.ignored AND p.room_id<>''
 ORDER BY s.chat_id,s.user_id LIMIT 20`, u.MXID)
	if err != nil {
		return
	}
	type target struct {
		cid, uid int64
		room     id.RoomID
	}
	var candidates []target
	for rows.Next() {
		var t target
		if rows.Scan(&t.cid, &t.uid, &t.room) != nil {
			rows.Close()
			return
		}
		candidates = append(candidates, t)
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	for _, t := range candidates {
		if ctx.Err() != nil {
			return
		}
		u.mu.RLock()
		active := u.MaxViewerID == viewer && u.MaxClient == client && u.IsAuthed && !u.PortalIgnored[t.cid] && u.PortalRooms[t.cid] == t.room
		kind := u.PortalChatTypes[t.cid]
		u.mu.RUnlock()
		if !active || (kind != "GROUP" && kind != "CHAT") || t.uid <= 0 || t.uid == viewer || t.uid == MaxSystemBotUserID {
			continue
		}
		limit, err := groupLimit(ctx, u.DB.db, u.MXID, viewer, t.cid, *AppConfig.Sync.GroupSenderLimit)
		if err != nil || limit == 0 {
			continue
		}
		unlock := acquireKeyedMutex(&senderSetupLocks, string(t.room))
		u.refreshJoinedGroupSender(ctx, t.cid, t.uid, t.room, viewer)
		unlock()
	}
}

func (u *User) refreshJoinedGroupSender(ctx context.Context, cid, uid int64, room id.RoomID, viewer int64) {
	owner, err := requiredRoomRecipient(ctx, room)
	if err != nil || owner != u.MXID {
		return
	}
	ghost := getGhostMXID(uid)
	member, err := as.StateStore.TryGetMember(ctx, room, ghost)
	if err != nil || member == nil || member.Membership != event.MembershipJoin {
		return
	}
	if AppConfig.Bridge.Encryption.signedGroupsFor(owner) {
		if err := prepareJoinedGroupDevice(ctx, room, owner, ghost); err != nil {
			log.Print("[Signed sender] Group device preparation failed")
		}
	}
	if member.AvatarURL != "" {
		return
	}
	info := u.groupContact(ctx, uid, viewer)
	avatar := uploadSenderPhoto(ctx, info.avatarURL)
	if avatar == "" {
		return
	}
	u.mu.RLock()
	active := u.IsAuthed && viewer == u.MaxViewerID && !u.PortalIgnored[cid] && u.PortalRooms[cid] == room
	u.mu.RUnlock()
	if !active {
		return
	}
	// Recheck after network I/O. A membership PUT can itself cause a join.
	if owner, err = requiredRoomRecipient(ctx, room); err != nil || owner != u.MXID {
		return
	}
	member, err = as.StateStore.TryGetMember(ctx, room, ghost)
	if err != nil || member == nil || member.Membership != event.MembershipJoin || member.AvatarURL != "" {
		return
	}
	updated := *member
	updated.AvatarURL = avatar
	if _, err = as.Client(ghost).SendStateEvent(ctx, room, event.StateMember, string(ghost), &updated); err == nil {
		senderProfiles.Delete(portalSender{room, ghost})
	}
}

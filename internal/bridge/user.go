package bridge

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

type PendingAuthInfo struct {
	Phone     string
	Token     string
	DeviceID  string
	CreatedAt time.Time
}

type PendingChatDeletion struct {
	ChatID    int64
	RoomID    id.RoomID
	Title     string
	ExpiresAt time.Time
}

type OutboxType string

const (
	OutboxTypeText     OutboxType = "TEXT"
	OutboxTypeReply    OutboxType = "REPLY"
	OutboxTypeEdit     OutboxType = "EDIT"
	OutboxTypeLocation OutboxType = "LOCATION"
	OutboxTypeReaction OutboxType = "REACTION"
)

type OutboxItem struct {
	Type          OutboxType
	ChatID        int64
	Text          string
	ReplyToID     int64
	MaxMsgID      int64
	Emoji         string
	Attaches      []map[string]interface{}
	TargetEventID id.EventID
	MatrixEvtID   id.EventID
	RoomID        id.RoomID
	CreatedAt     time.Time
}

type User struct {
	MXID id.UserID
	DB   *Database

	// Core user identity and session state
	MaxViewerID   int64
	Phone         string
	Token         string
	DeviceID      string
	ControlRoomID id.RoomID
	SpaceRoomID   id.RoomID
	IsAuthed      bool

	MaxClient     *maxgo.Client
	pendingCall   *pendingCall
	ringProbeUsed bool

	// In-memory portal caches
	PortalRooms         map[int64]id.RoomID
	PortalTitles        map[int64]string
	PortalAvatars       map[int64]string
	PortalBadgedAvatars map[int64]string
	PortalAvatarHashes  map[int64]string
	PortalTopics        map[int64]string
	PortalChatTypes     map[int64]string
	PortalCanWrite      map[int64]bool
	PortalFirstMsgID    map[int64]int64
	PortalLastMsgID     map[int64]int64
	PortalIgnored       map[int64]bool
	PortalLastEvent     map[int64]id.EventID
	PortalLinks         map[int64]string

	// Transient mappings
	SentCIDs        sync.Map // CID (int64) -> sentMessageInfo
	ChatToUserID    sync.Map // ChatID (int64) -> UserID (int64)
	privateContacts sync.Map // MAX user ID -> contactResolvedInfo, scoped to this login
	serviceContacts sync.Map // known MAX bot and official user IDs
	PendingSMSAuth  *PendingAuthInfo

	// Outgoing retry queue
	outboxQueue  []OutboxItem
	outboxMu     sync.Mutex
	deliveryMu   sync.Mutex
	deliveryWake chan struct{}

	ListChatsReplyRoom id.RoomID

	// Per-user indexed chat list for the chats command
	ChatListIndex      []int64
	ChatListIndexMu    sync.RWMutex
	disconnectTimer    *time.Timer
	disconnectNotified bool
	clientCancel       context.CancelFunc
	loginPending       bool
	lastStateRetry     time.Time

	PendingDeletion *PendingChatDeletion

	postAuthMu    sync.Mutex
	catchupMu     sync.Mutex
	catchupStatus string
	mu            sync.RWMutex
}

func NewUser(dbUser *DBUser, db *Database) *User {
	u := &User{
		deliveryWake:        make(chan struct{}, 1),
		MXID:                dbUser.MXID,
		DB:                  db,
		MaxViewerID:         dbUser.MaxViewerID,
		Phone:               dbUser.Phone,
		Token:               dbUser.Token,
		DeviceID:            dbUser.DeviceID,
		ControlRoomID:       dbUser.ControlRoomID,
		SpaceRoomID:         dbUser.SpaceRoomID,
		IsAuthed:            dbUser.IsAuthed || (dbUser.Token != "" && dbUser.MaxViewerID != 0),
		PortalRooms:         make(map[int64]id.RoomID),
		PortalTitles:        make(map[int64]string),
		PortalAvatars:       make(map[int64]string),
		PortalBadgedAvatars: make(map[int64]string),
		PortalAvatarHashes:  make(map[int64]string),
		PortalTopics:        make(map[int64]string),
		PortalChatTypes:     make(map[int64]string),
		PortalCanWrite:      make(map[int64]bool),
		PortalFirstMsgID:    make(map[int64]int64),
		PortalLastMsgID:     make(map[int64]int64),
		PortalIgnored:       make(map[int64]bool),
		PortalLastEvent:     make(map[int64]id.EventID),
		PortalLinks:         make(map[int64]string),
	}

	u.loadPortals()
	return u
}

func (u *User) loadPortals() {
	if u.DB == nil {
		return
	}
	portals, err := u.DB.GetAllPortalsForUser(u.MXID)
	if err != nil {
		log.Printf("[User %s] Error loading portals: %v", u.MXID, err)
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	for _, p := range portals {
		u.PortalRooms[p.ChatID] = p.RoomID
		SetRoomChatIDMapping(p.RoomID, p.ChatID)
		if p.Title != "" || AppConfig.Sync.ManualPortals {
			u.PortalTitles[p.ChatID] = p.Title
		}
		if p.Avatar != "" {
			u.PortalAvatars[p.ChatID] = p.Avatar
		}
		if p.AvatarHash != "" {
			u.PortalAvatarHashes[p.ChatID] = p.AvatarHash
		}
		if p.BadgedAvatar != "" {
			u.PortalBadgedAvatars[p.ChatID] = p.BadgedAvatar
			if p.RoomID != "" {
				currentRoomAvatars.Store(p.RoomID, p.BadgedAvatar)
			}
			targetID := resolveTargetUserID(u, p.ChatID)
			if p.Avatar != "" {
				cleanURL := normalizeAvatarURL(p.Avatar)
				if cleanURL != "" {
					urlKey := fmt.Sprintf("badge:url:%d:%s:%s", targetID, cleanURL, p.Title)
					badgedMXCCache.Store(urlKey, p.BadgedAvatar)
				}
			}
			if p.AvatarHash != "" {
				hashKey := fmt.Sprintf("badge:hash:%d:%s:%s", targetID, p.AvatarHash, p.Title)
				badgedMXCCache.Store(hashKey, p.BadgedAvatar)
			}
		}
		if p.Topic != "" {
			u.PortalTopics[p.ChatID] = p.Topic
		}
		if p.ChatType != "" {
			u.PortalChatTypes[p.ChatID] = p.ChatType
		}
		u.PortalFirstMsgID[p.ChatID] = p.FirstMsgID
		u.PortalLastMsgID[p.ChatID] = p.LastMsgID
		u.PortalIgnored[p.ChatID] = p.Ignored
	}
	log.Printf("[User %s] Loaded %d portals from database.", u.MXID, len(portals))
}

// saveToDBLocked persists user state to the database. Caller must hold u.mu (Lock or RLock).
func (u *User) saveToDBLocked() error {
	if u.DB == nil {
		return nil
	}
	isAuthed := u.IsAuthed
	if !isAuthed && u.Token != "" && u.MaxViewerID != 0 {
		isAuthed = true
	}
	dbUser := &DBUser{
		MXID:          u.MXID,
		MaxViewerID:   u.MaxViewerID,
		Phone:         u.Phone,
		Token:         u.Token,
		DeviceID:      u.DeviceID,
		ControlRoomID: u.ControlRoomID,
		SpaceRoomID:   u.SpaceRoomID,
		IsAuthed:      isAuthed,
	}
	return u.DB.SaveUser(dbUser)
}

func (u *User) SaveToDB() error {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.saveToDBLocked()
}

func (u *User) GetPortalRoom(chatID int64) id.RoomID {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if AppConfig.Sync.ManualPortals {
		// A DM and a group with opposite IDs are separate approvals.
		if u.PortalIgnored[chatID] {
			return ""
		}
		return u.PortalRooms[chatID]
	}
	if rid, ok := u.PortalRooms[chatID]; ok && rid != "" {
		return rid
	}
	if rid, ok := u.PortalRooms[-chatID]; ok && rid != "" {
		return rid
	}
	return ""
}

func (u *User) GetPortalTitle(chatID int64) string {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if t, ok := u.PortalTitles[chatID]; ok && t != "" {
		return t
	}
	if t, ok := u.PortalTitles[-chatID]; !AppConfig.Sync.ManualPortals && ok && t != "" {
		return t
	}
	return ""
}

func (u *User) GetPortalAvatar(chatID int64) string {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if a, ok := u.PortalAvatars[chatID]; ok && a != "" {
		return a
	}
	if a, ok := u.PortalAvatars[-chatID]; !AppConfig.Sync.ManualPortals && ok && a != "" {
		return a
	}
	return ""
}

func (u *User) GetPortalBadgedAvatar(chatID int64) string {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if ba, ok := u.PortalBadgedAvatars[chatID]; ok && ba != "" {
		return ba
	}
	if ba, ok := u.PortalBadgedAvatars[-chatID]; !AppConfig.Sync.ManualPortals && ok && ba != "" {
		return ba
	}
	return ""
}

func (u *User) GetPortalTopic(chatID int64) string {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if tp, ok := u.PortalTopics[chatID]; ok && tp != "" {
		return tp
	}
	if tp, ok := u.PortalTopics[-chatID]; !AppConfig.Sync.ManualPortals && ok && tp != "" {
		return tp
	}
	return ""
}

func (u *User) GetPortalChatType(chatID int64) string {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if ct, ok := u.PortalChatTypes[chatID]; ok && ct != "" {
		return ct
	}
	if ct, ok := u.PortalChatTypes[-chatID]; !AppConfig.Sync.ManualPortals && ok && ct != "" {
		return ct
	}
	return ""
}

func (u *User) GetPortalLink(chatID int64) string {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.PortalLinks == nil {
		return ""
	}
	if l, ok := u.PortalLinks[chatID]; ok && l != "" {
		return l
	}
	if l, ok := u.PortalLinks[-chatID]; ok && l != "" {
		return l
	}
	return ""
}

func (u *User) SetPortalLink(chatID int64, link string) {
	if u == nil || link == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.PortalLinks == nil {
		u.PortalLinks = make(map[int64]string)
	}
	u.PortalLinks[chatID] = link
	if chatID < 0 {
		u.PortalLinks[-chatID] = link
	} else if chatID > 0 {
		u.PortalLinks[-chatID] = link
	}
}

func (u *User) GetChatIDByRoomID(roomID id.RoomID) int64 {
	if u == nil || roomID == "" {
		return 0
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	for cid, rid := range u.PortalRooms {
		if rid == roomID {
			return cid
		}
	}
	return 0
}

func (u *User) SavePortal(chatID int64) {
	if u.DB == nil {
		return
	}
	u.mu.RLock()
	viewer := u.MaxViewerID
	p := &DBPortal{
		ChatID:       chatID,
		ReceiverMXID: u.MXID,
		RoomID:       u.PortalRooms[chatID],
		Title:        u.PortalTitles[chatID],
		Avatar:       u.PortalAvatars[chatID],
		BadgedAvatar: u.PortalBadgedAvatars[chatID],
		AvatarHash:   u.PortalAvatarHashes[chatID],
		Topic:        u.PortalTopics[chatID],
		ChatType:     u.PortalChatTypes[chatID],
		FirstMsgID:   u.PortalFirstMsgID[chatID],
		LastMsgID:    u.PortalLastMsgID[chatID],
		Ignored:      u.PortalIgnored[chatID],
	}
	u.mu.RUnlock()
	if p.RoomID != "" {
		SetRoomChatIDMapping(p.RoomID, p.ChatID)
	}
	if chatID != 0 && (p.Ignored || p.RoomID == "") {
		u.cancelPending(chatID)
	}
	if err := u.DB.SavePortal(p); err == nil && AppConfig.Sync.CatchupLimit > 0 {
		if err := u.DB.seedHistory(p, viewer, time.Now().UnixMilli()); err != nil {
			log.Print("[Catchup] Could not initialize portal checkpoint")
		}
	}
}

func (u *User) DeletePortal(chatID int64) {
	ids := []int64{chatID}
	if !AppConfig.Sync.ManualPortals {
		ids = append(ids, -chatID)
	}
	u.mu.Lock()
	for _, cid := range ids {
		DeleteRoomChatIDMapping(u.PortalRooms[cid])
		delete(u.PortalRooms, cid)
		delete(u.PortalTitles, cid)
		delete(u.PortalAvatars, cid)
		delete(u.PortalBadgedAvatars, cid)
		delete(u.PortalAvatarHashes, cid)
		delete(u.PortalTopics, cid)
		delete(u.PortalChatTypes, cid)
		delete(u.PortalFirstMsgID, cid)
		delete(u.PortalLastMsgID, cid)
		delete(u.PortalIgnored, cid)
	}
	u.mu.Unlock()

	if u.DB != nil {
		for _, cid := range ids {
			u.cancelPending(cid)
			_ = u.DB.DeletePortal(cid, u.MXID)
		}
	}
}

func (u *User) ClearPortals() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.cancelPending(0)
	for _, rID := range u.PortalRooms {
		if rID != "" {
			DeleteRoomChatIDMapping(rID)
		}
	}
	u.PortalRooms = make(map[int64]id.RoomID)
	u.PortalTitles = make(map[int64]string)
	u.PortalAvatars = make(map[int64]string)
	u.PortalBadgedAvatars = make(map[int64]string)
	u.PortalTopics = make(map[int64]string)
	u.PortalChatTypes = make(map[int64]string)
	u.PortalFirstMsgID = make(map[int64]int64)
	u.PortalLastMsgID = make(map[int64]int64)
	u.PortalIgnored = make(map[int64]bool)
	u.PortalLastEvent = make(map[int64]id.EventID)
	u.mu.Unlock()

	if u.DB != nil {
		_ = u.DB.DeleteAllPortalsForUser(u.MXID)
	}
}

// StartClient opens or reconnects the user's MAX WebSocket client and wires packet handlers.
func (u *User) StartClient(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	u.mu.Lock()
	if u.Token == "" {
		u.mu.Unlock()
		return fmt.Errorf("no saved MAX session")
	}
	if u.MaxClient != nil {
		if u.MaxClient.IsConnected() {
			u.mu.Unlock()
			return nil
		}
		log.Printf("[User %s] Closing existing offline/reconnecting client before starting new one...", u.MXID)
		u.stopClientLocked()
	}

	wsURL := AppConfig.MAX.WSURL
	if wsURL == "" {
		wsURL = maxgo.DefaultWSURL
	}
	appKey := AppConfig.MAX.AppKey
	if appKey == "" {
		appKey = maxgo.DefaultAppKey
	}

	if u.DeviceID == "" {
		u.DeviceID = generateMaxDeviceID()
		_ = u.saveToDBLocked()
	}

	client := maxgo.NewClient(wsURL, appKey)
	client.ConfirmSends = AppConfig.Sync.OutboxTTLSeconds > 0
	if AppConfig.MAX.AppVersion != "" {
		client.SetAppVersion(AppConfig.MAX.AppVersion)
	}
	client.SetMaxDeviceID(u.DeviceID)
	if u.Token != "" {
		client.SetAuth(u.Token, u.MaxViewerID)
	}

	clientCtx, cancel := context.WithCancel(ctx)
	u.clientCancel = cancel
	u.MaxClient = client

	client.OnDisconnect = func() { u.noteOffline(client) }
	client.OnConnect = func() {
		if AppConfig.Sync.CatchupLimit > 0 && u.DB != nil {
			go u.watchHistory(clientCtx, client, client.ConnectionDone())
		}
		u.noteReady(client)
	}

	// Dispatch packets asynchronously so handlers never block readLoop.
	client.OnPacket(func(pkt *maxgo.Packet) {
		// Process rejection before the dialer's retry loop can pick up the token.
		if sessionRejected(pkt) {
			u.expireSession(client)
			return
		}

		go func(p *maxgo.Packet) {
			timeout := 30 * time.Second
			if p.Opcode == maxgo.OpcodeGetMessages || p.Opcode == 33 || p.Opcode == 49 {
				timeout = 3 * time.Minute
			}
			pktCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			u.mu.RLock()
			current := u.MaxClient == client
			u.mu.RUnlock()
			if current {
				RouteUserPacket(context.WithValue(pktCtx, packetClientKey{}, client), u, p)
			}
		}(pkt)
	})

	u.mu.Unlock()
	go client.ConnectWithRetry(clientCtx)
	go u.startOutboxWorker(clientCtx)

	return nil
}

func (u *User) EnqueueOutbox(item OutboxItem) {
	u.outboxMu.Lock()
	defer u.outboxMu.Unlock()
	item.CreatedAt = time.Now()
	u.outboxQueue = append(u.outboxQueue, item)
	log.Printf("[User %s Outbox] Enqueued %s message for ChatID=%d (queue size: %d)", u.MXID, item.Type, item.ChatID, len(u.outboxQueue))
}

func (u *User) FlushOutbox(ctx context.Context) {
	if AppConfig.Sync.OutboxTTLSeconds > 0 {
		u.wakeDelivery()
		return
	}
	u.outboxMu.Lock()
	if len(u.outboxQueue) == 0 {
		u.outboxMu.Unlock()
		return
	}
	items := make([]OutboxItem, len(u.outboxQueue))
	copy(items, u.outboxQueue)
	u.outboxQueue = nil
	u.outboxMu.Unlock()

	u.mu.RLock()
	client := u.MaxClient
	u.mu.RUnlock()

	if client == nil || !client.IsReady() {
		// Re-queue if still disconnected.
		u.outboxMu.Lock()
		u.outboxQueue = append(items, u.outboxQueue...)
		u.outboxMu.Unlock()
		return
	}

	log.Printf("[User %s Outbox] Flushing %d queued messages...", u.MXID, len(items))
	var failed []OutboxItem
	for _, item := range items {
		if time.Since(item.CreatedAt) > 30*time.Second {
			log.Printf("[User %s Outbox] Dropping expired message for ChatID=%d (age: %v)", u.MXID, item.ChatID, time.Since(item.CreatedAt))
			if item.RoomID != "" {
				sendEncryptedNotice(ctx, item.RoomID, "Не удалось доставить сообщение в MAX: превышено время ожидания соединения.")
			}
			continue
		}

		var sentCID int64
		var err error
		if item.Type != OutboxTypeReaction {
			sentCID = client.NextCID()
			registerOutgoingCID(sentCID, item.MatrixEvtID)
		}
		switch item.Type {
		case OutboxTypeText:
			_, err = client.SendMessageCID(item.ChatID, sentCID, item.Text)
		case OutboxTypeReply:
			_, err = client.SendMessageWithReplyCID(item.ChatID, sentCID, item.Text, item.ReplyToID)
		case OutboxTypeEdit:
			_, err = client.EditMessageCID(item.ChatID, sentCID, item.MaxMsgID, item.Text)
		case OutboxTypeLocation:
			_, err = client.SendMessageWithAttachesCID(item.ChatID, sentCID, "", item.Attaches)
		case OutboxTypeReaction:
			err = client.SendReaction(item.ChatID, item.MaxMsgID, item.Emoji)
		}

		if err != nil {
			rollbackOutgoingCID(sentCID)
			log.Printf("[User %s Outbox] Error sending %s to ChatID=%d: %v", u.MXID, item.Type, item.ChatID, err)
			failed = append(failed, item)
		} else {
			log.Printf("[User %s Outbox SUCCESS] Sent %s to MAX ChatID=%d (CID: %d)", u.MXID, item.Type, item.ChatID, sentCID)
		}
	}

	if len(failed) > 0 {
		u.outboxMu.Lock()
		u.outboxQueue = append(failed, u.outboxQueue...)
		u.outboxMu.Unlock()
	}
}

func (u *User) startOutboxWorker(ctx context.Context) {
	if AppConfig.Sync.OutboxTTLSeconds > 0 {
		u.deliveryWorker(ctx)
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			u.mu.RLock()
			online := u.MaxClient != nil && u.MaxClient.IsReady()
			u.mu.RUnlock()
			if online {
				u.FlushOutbox(ctx)
			}
		}
	}
}

func (u *User) StopClient() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stopClientLocked()
}

func (u *User) stopClientLocked() {
	if u.clientCancel != nil {
		u.clientCancel()
		u.clientCancel = nil
	}
	if u.disconnectTimer != nil {
		u.disconnectTimer.Stop()
		u.disconnectTimer = nil
	}
	u.disconnectNotified = false
	u.loginPending = false
	u.catchupStatus = ""
	u.lastStateRetry = time.Time{}
	if u.MaxClient != nil {
		u.MaxClient.Close()
		u.clearPendingCallLocked()
		u.MaxClient = nil
	}
}

func (u *User) Logout(ctx context.Context) {
	CancelLogin(u.MXID)
	clearUserPendingSearch(u)
	pendingSearchRoom.Delete(string(u.MXID))
	u.mu.Lock()
	u.stopClientLocked()
	u.cancelPending(0)
	u.Token = ""
	u.MaxViewerID = 0
	u.Phone = ""
	u.IsAuthed = false
	u.privateContacts.Clear()
	u.serviceContacts.Clear()
	u.ChatToUserID.Clear()
	_ = u.saveToDBLocked()
	u.mu.Unlock()
	log.Printf("[User %s] Logged out successfully.", u.MXID)
}

func (u *User) GetControlRoom() id.RoomID {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.ControlRoomID
}

// EnsureControlRoom returns the user's existing control DM room or creates a new one.
func (u *User) EnsureControlRoom(ctx context.Context) id.RoomID {
	if u == nil {
		return ""
	}
	ctrl := u.GetControlRoom()
	if ctrl != "" {
		return ctrl
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ControlRoomID != "" {
		return u.ControlRoomID
	}
	if as == nil {
		return ""
	}
	req := &mautrix.ReqCreateRoom{
		InitialState: initialEncryptionState(),
		Name:         "MAX Bridge",
		Topic:        "Управление мостом MAX",
		Visibility:   "private",
		IsDirect:     true,
		Invite:       []id.UserID{u.MXID},
	}
	newRoom, err := as.BotIntent().CreateRoom(ctx, req)
	if err != nil {
		log.Printf("[EnsureControlRoom Error] Failed to create DM for %s: %v", u.MXID, err)
		return ""
	}
	u.ControlRoomID = newRoom.RoomID
	_ = u.saveToDBLocked()
	log.Printf("[EnsureControlRoom] Created new control room %s for %s", newRoom.RoomID, u.MXID)
	return newRoom.RoomID
}

func (u *User) SetControlRoom(rID id.RoomID) {
	u.mu.Lock()
	u.ControlRoomID = rID
	u.mu.Unlock()
	_ = u.SaveToDB()
}

func (u *User) GetSpaceRoom() id.RoomID {
	if u == nil {
		return ""
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.SpaceRoomID
}

func (u *User) SetSpaceRoom(rID id.RoomID) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.SpaceRoomID = rID
	u.mu.Unlock()
	_ = u.SaveToDB()
}

func (u *User) SetChatListIndex(indices []int64) {
	if u == nil {
		return
	}
	u.ChatListIndexMu.Lock()
	defer u.ChatListIndexMu.Unlock()
	u.ChatListIndex = indices
}

func (u *User) GetChatByListIndex(idx int) int64 {
	if u == nil {
		return 0
	}
	u.ChatListIndexMu.RLock()
	if idx > 0 && idx <= len(u.ChatListIndex) {
		res := u.ChatListIndex[idx-1]
		u.ChatListIndexMu.RUnlock()
		return res
	}
	u.ChatListIndexMu.RUnlock()

	u.RebuildChatListIndex()

	u.ChatListIndexMu.RLock()
	defer u.ChatListIndexMu.RUnlock()
	if idx > 0 && idx <= len(u.ChatListIndex) {
		return u.ChatListIndex[idx-1]
	}
	return 0
}

func (u *User) RebuildChatListIndex() {
	if u == nil {
		return
	}
	groups, direct, bots := getSortedChatEntries(u)
	newIndex := make([]int64, 0, len(groups)+len(direct)+len(bots))
	for _, item := range groups {
		newIndex = append(newIndex, item.id)
	}
	for _, item := range direct {
		newIndex = append(newIndex, item.id)
	}
	for _, item := range bots {
		newIndex = append(newIndex, item.id)
	}
	u.SetChatListIndex(newIndex)
}

func (u *User) Localpart() string {
	if u == nil || u.MXID == "" {
		return ""
	}
	lp, _, err := u.MXID.Parse()
	if err != nil {
		raw := string(u.MXID)
		raw = strings.TrimPrefix(raw, "@")
		parts := strings.SplitN(raw, ":", 2)
		return parts[0]
	}
	return lp
}

// RunPostAuthSync runs serialized post-authentication synchronization for the user.
func (u *User) RunPostAuthSync(ctx context.Context, pendingContactUIDs []int64) {
	if u == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	u.postAuthMu.Lock()
	defer u.postAuthMu.Unlock()

	if len(pendingContactUIDs) > 0 {
		resolveContactsBatchForUser(ctx, u, pendingContactUIDs)
	}
	ensureSpaceAndPortalsForUser(ctx, u, false)
	cleanupSelfGhostsForUser(ctx, u)
	if !AppConfig.Sync.useLazyGhosts() {
		resolveUnresolvedGhosts(ctx)
	}

	u.mu.RLock()
	client := u.MaxClient
	portalCIDs := make([]int64, 0, len(u.PortalRooms))
	for cid, roomID := range u.PortalRooms {
		if AppConfig.Sync.ManualPortals && u.PortalIgnored[cid] {
			continue
		}
		if cid != 0 && (!AppConfig.Sync.useLazyGhosts() || roomID != "") {
			portalCIDs = append(portalCIDs, cid)
		}
	}
	u.mu.RUnlock()

	if client != nil && client.IsConnected() {
		for _, cid := range portalCIDs {
			_ = client.FocusChat(cid)
		}
	}

	SyncUserPortalsBadgedAvatars(ctx, u)
	u.refreshJoinedGroupSenders(ctx)
}

func (u *User) RequestChatHistory(ctx context.Context, chatID int64, fromMsgID int64, forward, backward int, replyRoom id.RoomID) error {
	if u == nil {
		return fmt.Errorf("user is nil")
	}
	u.mu.RLock()
	client := u.MaxClient
	u.mu.RUnlock()
	if client == nil {
		return fmt.Errorf("client not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fetchCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		fetchCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	pkt, err := client.GetMessagesSync(fetchCtx, chatID, fromMsgID, forward, backward)
	if err != nil {
		return err
	}
	processHistoryResponse(ctx, u, chatID, replyRoom, pkt)
	return nil
}

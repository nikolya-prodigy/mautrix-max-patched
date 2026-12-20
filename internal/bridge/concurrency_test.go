package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"

	"github.com/gorilla/websocket"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func initTestDB(t *testing.T) *Database {
	t.Helper()
	prevDB := globalDB
	db, err := InitDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("InitDatabase failed: %v", err)
	}
	t.Cleanup(func() {
		globalDB = prevDB
		_ = db.Close()
	})
	return db
}

func resetContactTestCaches(t *testing.T) {
	t.Helper()
	cleanup := func() {
		contactNames = sync.Map{}
		ghostAvatars = sync.Map{}
		unresolvedContacts.Clear()
		contactFlightMu.Lock()
		contactFlights = make(map[int64]*contactFlight)
		contactFlightMu.Unlock()
	}
	cleanup()
	t.Cleanup(cleanup)
}

func TestGetUserByRoomIDNoDeadlock(t *testing.T) {
	db := initTestDB(t)
	prevUM := globalUserManager
	t.Cleanup(func() { globalUserManager = prevUM })

	um := NewUserManager(db)
	aliceMXID := id.UserID("@alice:test.local")
	if err := db.SaveUser(&DBUser{
		MXID:     aliceMXID,
		IsAuthed: true,
	}); err != nil {
		t.Fatalf("SaveUser failed: %v", err)
	}
	// Store the portal in DB without loading it into u.PortalRooms so GetUserByRoomID hits the DB -> GetUserByMXID path.
	roomID := id.RoomID("!room101:test.local")
	if err := db.SavePortal(&DBPortal{
		ChatID:       101,
		ReceiverMXID: aliceMXID,
		RoomID:       roomID,
		Title:        "Test Room",
	}); err != nil {
		t.Fatalf("SavePortal failed: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					got := um.GetUserByRoomID(roomID)
					if got == nil || got.MXID != aliceMXID {
						t.Errorf("GetUserByRoomID returned unexpected user: %+v", got)
					}
					_ = um.GetUserByMXID(aliceMXID, false)
					_ = um.GetAllUsers()
					_ = idx
				}
			}(i)
		}
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("GetUserByRoomID deadlocked")
	}
}

func TestParseChatTargetsAndRebuildNoDeadlock(t *testing.T) {
	resetContactTestCaches(t)
	db := initTestDB(t)
	u := NewUser(&DBUser{
		MXID:        id.UserID("@bob:test.local"),
		MaxViewerID: 1000,
		IsAuthed:    true,
	}, db)
	u.PortalTitles[-10] = "Group A"
	u.PortalTitles[-20] = "Group B"
	u.PortalTitles[1055] = "User C"
	u.PortalRooms[-10] = "!ga:test.local"
	u.PortalRooms[-20] = "!gb:test.local"
	u.PortalChatTypes[-10] = "GROUP"
	u.PortalChatTypes[-20] = "GROUP"
	u.PortalChatTypes[1055] = "DIALOG"

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 50; k++ {
					res := parseChatTargets(u, "1-2")
					if len(res) == 0 {
						t.Errorf("expected targets for 1-2, got empty")
					}
					_ = parseChatTargets(u, "1, 2")
					_ = parseChatTargets(u, "Group A")
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 200; k++ {
				u.mu.Lock()
				u.PortalTitles[-30] = fmt.Sprintf("Group Dynamic %d", k)
				u.PortalChatTypes[-30] = "GROUP"
				u.mu.Unlock()
				u.RebuildChatListIndex()
			}
		}()
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("parseChatTargets / RebuildChatListIndex deadlocked")
	}
}

func TestSavePortalAndRotateSessionsNoRace(t *testing.T) {
	db := initTestDB(t)
	prevUM := globalUserManager
	prevCrypto := cryptoHelper
	t.Cleanup(func() {
		globalUserManager = prevUM
		cryptoHelper = prevCrypto
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "whoami"):
			_, _ = w.Write([]byte(`{"user_id":"@maxbot:test.local","device_id":"TESTBOTDEV"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	botCli, err := mautrix.NewClient(srv.URL, id.UserID("@maxbot:test.local"), "test-as-token")
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	botCli.DeviceID = id.DeviceID("TESTBOTDEV")
	ch, err := cryptohelper.NewCryptoHelper(botCli, []byte("test-passphrase-12345"), filepath.Join(t.TempDir(), "crypto.db"))
	if err != nil {
		t.Fatalf("NewCryptoHelper failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ch.Init(ctx); err != nil {
		t.Fatalf("CryptoHelper.Init failed: %v", err)
	}
	defer ch.Close()
	cryptoHelper = ch

	um := NewUserManager(db)
	userMXID := id.UserID("@carol:test.local")
	_ = db.SaveUser(&DBUser{MXID: userMXID, IsAuthed: true, ControlRoomID: "!ctrl:test.local"})
	u := um.GetUserByMXID(userMXID, true)
	u.mu.Lock()
	u.PortalRooms[10] = "!p10:test.local"
	u.PortalTitles[10] = "Portal 10"
	u.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				cid := int64(20 + (idx*20 + j)%5)
				u.mu.Lock()
				u.ControlRoomID = id.RoomID(fmt.Sprintf("!ctrl_%d:test.local", j%3))
				u.PortalRooms[cid] = id.RoomID(fmt.Sprintf("!room_%d:test.local", cid))
				u.PortalTitles[cid] = fmt.Sprintf("Title %d", j)
				u.mu.Unlock()
				u.SavePortal(cid)
			}
		}(i)
	}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rotateOutboundSessionsForUser(ctx, userMXID, "!extra:test.local")
			}
		}()
	}
	wg.Wait()
}

func TestOutgoingCIDPreRegistration(t *testing.T) {
	sentCIDs.Clear()
	cidToEventID = sync.Map{}
	t.Cleanup(func() {
		sentCIDs.Clear()
		cidToEventID = sync.Map{}
	})

	cid := int64(987654321)
	evtID := id.EventID("$ev123")
	registerOutgoingCID(cid, evtID)

	if _, ok := sentCIDs.Load(cid); !ok {
		t.Fatal("expected sentCIDs to contain CID immediately after registerOutgoingCID")
	}
	if gotEvt, ok := cidToEventID.Load(cid); !ok || gotEvt.(id.EventID) != evtID {
		t.Fatalf("expected cidToEventID[%d] == %s, got %v", cid, evtID, gotEvt)
	}

	rollbackOutgoingCID(cid)
	if _, ok := sentCIDs.Load(cid); ok {
		t.Fatal("expected sentCIDs to remove CID after rollbackOutgoingCID")
	}
	if _, ok := cidToEventID.Load(cid); ok {
		t.Fatal("expected cidToEventID to remove CID after rollbackOutgoingCID")
	}
}

func TestRelayedMarkerAndSeenMatrixEventsDedup(t *testing.T) {
	seenMatrixEventsMu.Lock()
	seenMatrixEvents = make(map[id.EventID]time.Time)
	seenMatrixEventsMu.Unlock()

	structContent := event.MessageEventContent{
		MsgType:       event.MsgText,
		Body:          "hello world",
		Format:        event.FormatHTML,
		FormattedBody: "<b>hello world</b>",
	}
	marked := withRelayedMarker(structContent)
	if v, ok := marked[relayedMarkerKey].(bool); !ok || !v {
		t.Fatalf("expected %s=true in marked map", relayedMarkerKey)
	}
	if marked["body"] != "hello world" || marked["msgtype"] != "m.text" {
		t.Fatalf("marked payload lost original fields: %+v", marked)
	}

	rawBytes, err := json.Marshal(marked)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	evt := &event.Event{
		ID:   id.EventID("$evtMarker1"),
		Type: event.EventMessage,
	}
	if err := json.Unmarshal(rawBytes, &evt.Content); err != nil {
		t.Fatalf("json.Unmarshal Content failed: %v", err)
	}
	if !hasRelayedMarker(evt) {
		t.Fatal("expected hasRelayedMarker(evt) to return true")
	}
	if err := evt.Content.ParseRaw(event.EventMessage); err != nil {
		t.Fatalf("ParseRaw with relayed marker failed: %v", err)
	}

	if markMatrixEventSeen(evt.ID) {
		t.Fatal("first markMatrixEventSeen should return false")
	}
	if !markMatrixEventSeen(evt.ID) {
		t.Fatal("second markMatrixEventSeen should return true")
	}
	if markMatrixEventSeen("") {
		t.Fatal("empty EventID should return false")
	}
}

func TestToDeviceKeyNotifyBroadcast(t *testing.T) {
	const waiters = 10
	ch := getToDeviceKeyNotifyChan()

	woken := make(chan struct{}, waiters)
	for i := 0; i < waiters; i++ {
		go func(c <-chan struct{}) {
			<-c
			woken <- struct{}{}
		}(ch)
	}

	notifyToDeviceKeyArrived()

	for i := 0; i < waiters; i++ {
		select {
		case <-woken:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("timed out waiting for broadcast wakeup #%d", i)
		}
	}

	nextCh := getToDeviceKeyNotifyChan()
	select {
	case <-nextCh:
		t.Fatal("expected fresh unclosed notify channel after notifyToDeviceKeyArrived")
	default:
	}
}

func TestContactResolveNegativeCacheAndSingleflight(t *testing.T) {
	resetContactTestCaches(t)
	// This cache test has no Matrix appservice. Avoid launching a profile
	// update that outlives the test and reads the next test's globals.
	oldLazy := AppConfig.Sync.LazyGhosts
	AppConfig.Sync.LazyGhosts = true
	t.Cleanup(func() { AppConfig.Sync.LazyGhosts = oldLazy })

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	var contactRPCs atomic.Int32
	var batchSizesMu sync.Mutex
	var batchSizes []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var writeMu sync.Mutex
		sendPkt := func(cmd uint8, seq int16, opcode int16, payload interface{}) {
			raw, _ := maxgo.EncodePacket(cmd, seq, opcode, payload)
			writeMu.Lock()
			_ = conn.WriteMessage(websocket.BinaryMessage, raw)
			writeMu.Unlock()
		}

		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			pkt, err := maxgo.DecodePacket(data)
			if err != nil {
				continue
			}
			switch pkt.Opcode {
			case maxgo.OpcodeInit:
				sendPkt(1, pkt.Seq, maxgo.OpcodeInit, map[string]interface{}{"ok": true})
			case maxgo.OpcodeLoginToken:
				sendPkt(1, pkt.Seq, maxgo.OpcodeLoginToken, map[string]interface{}{"ok": true})
			case maxgo.OpcodeGetChats:
				contactRPCs.Add(1)
				m, _ := pkt.Payload.(map[string]interface{})
				rawIDs, _ := m["contactIds"].([]interface{})
				batchSizesMu.Lock()
				batchSizes = append(batchSizes, len(rawIDs))
				batchSizesMu.Unlock()

				time.Sleep(25 * time.Millisecond)
				var respContacts []interface{}
				for _, rawID := range rawIDs {
					var uid int64
					switch v := rawID.(type) {
					case int64:
						uid = v
					case uint64:
						uid = int64(v)
					case *maxgo.MaxExtValue:
						if v != nil {
							uid = v.Value
						}
					}
					if uid == 5001 {
						respContacts = append(respContacts, map[string]interface{}{
							"id":        maxgo.NewMaxID(5001),
							"firstName": "Dmitry",
						})
					} else if uid >= 6000 && uid < 6100 {
						respContacts = append(respContacts, map[string]interface{}{
							"id":        maxgo.NewMaxID(uid),
							"firstName": fmt.Sprintf("BatchUser_%d", uid),
						})
					}
				}
				sendPkt(1, pkt.Seq, maxgo.OpcodeGetChats, map[string]interface{}{
					"contacts": respContacts,
				})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cli := maxgo.NewClient(wsURL, "")
	cli.SetAuth("tok", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cli.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer cli.Close()

	u := &User{
		MXID:        id.UserID("@tester:test.local"),
		MaxClient:   cli,
		PortalRooms: make(map[int64]id.RoomID),
	}

	// Singleflight per ID: 20 concurrent calls produce a single WS request.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name, _ := resolveContactProfileForUser(ctx, u, 5001)
			if name != "Dmitry" {
				t.Errorf("expected 'Dmitry', got %q", name)
			}
		}()
	}
	wg.Wait()
	if contactRPCs.Load() != 1 {
		t.Fatalf("expected 1 singleflight Opcode 32 request, got %d", contactRPCs.Load())
	}

	// Negative cache: missing contact 5002 is cached, then invalidated by Opcode 131.
	name, _ := resolveContactProfileForUser(ctx, u, 5002)
	if name != "" {
		t.Fatalf("expected empty name for missing contact 5002, got %q", name)
	}
	rpcsAfterFirstMiss := contactRPCs.Load()
	name2, _ := resolveContactProfileForUser(ctx, u, 5002)
	if name2 != "" {
		t.Fatalf("expected empty cached miss for 5002, got %q", name2)
	}
	if contactRPCs.Load() != rpcsAfterFirstMiss {
		t.Fatalf("expected negative cache hit without new Opcode 32 call")
	}

	handleOpcodeContactUpdate(ctx, u, &maxgo.Packet{
		Opcode: maxgo.OpcodeNotifContactUpdate,
		Payload: map[string]interface{}{
			"contact": map[string]interface{}{
				"id":        maxgo.NewMaxID(5002),
				"firstName": "Elena",
			},
		},
	})
	name3, _ := resolveContactProfileForUser(ctx, u, 5002)
	if name3 != "Elena" {
		t.Fatalf("expected 'Elena' after Opcode 131 invalidated negative cache, got %q", name3)
	}

	// Batch resolution in chunks of 50 for 65 contacts -> 2 batches (50 + 15).
	batchSizesMu.Lock()
	batchSizes = nil
	batchSizesMu.Unlock()

	batchIDs := make([]int64, 65)
	for i := 0; i < 65; i++ {
		batchIDs[i] = int64(6000 + i)
	}
	resolved := resolveContactsBatchForUser(ctx, u, batchIDs)
	if len(resolved) != 65 {
		t.Fatalf("expected 65 resolved contacts, got %d", len(resolved))
	}
	batchSizesMu.Lock()
	defer batchSizesMu.Unlock()
	if len(batchSizes) != 2 || batchSizes[0] != 50 || batchSizes[1] != 15 {
		t.Fatalf("expected batch chunk sizes [50 15], got %v", batchSizes)
	}
}

func TestLockPortalCreationAndUserChatSerialization(t *testing.T) {
	u := &User{MXID: id.UserID("@locktest:test.local")}

	t.Run("LockPortalCreationSerializesSamePortal", func(t *testing.T) {
		var active atomic.Int32
		var maxActive atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				unlock := lockPortalCreation(u.MXID, 777)
				cur := active.Add(1)
				if cur > maxActive.Load() {
					maxActive.Store(cur)
				}
				time.Sleep(5 * time.Millisecond)
				active.Add(-1)
				unlock()
			}()
		}
		wg.Wait()
		if maxActive.Load() != 1 {
			t.Fatalf("expected max 1 concurrent portal creation holder, got %d", maxActive.Load())
		}
	})

	t.Run("LockUserChatSerializesSameChat", func(t *testing.T) {
		var active atomic.Int32
		var maxActive atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				unlock := lockUserChat(u, 888)
				cur := active.Add(1)
				if cur > maxActive.Load() {
					maxActive.Store(cur)
				}
				time.Sleep(5 * time.Millisecond)
				active.Add(-1)
				unlock()
			}()
		}
		wg.Wait()
		if maxActive.Load() != 1 {
			t.Fatalf("expected max 1 concurrent user chat holder, got %d", maxActive.Load())
		}
	})
}

func TestNormalizeAvatarURL(t *testing.T) {
	u1 := normalizeAvatarURL("https://i.oneme.ru/i?r=TOKEN_AAA")
	u2 := normalizeAvatarURL("https://i.oneme.ru/i?r=TOKEN_BBB")
	if u1 == u2 {
		t.Fatalf("expected distinct normalized URLs for different ?r= tokens, both got %q", u1)
	}
	if u1 != "https://i.oneme.ru/i?r=TOKEN_AAA" {
		t.Fatalf("unexpected normalized MAX URL: %q", u1)
	}

	uWithExtra := normalizeAvatarURL("https://i.oneme.ru/i?r=TOKEN_AAA&expires=999999#frag")
	if uWithExtra != u1 {
		t.Fatalf("expected ephemeral params/fragment to be stripped while keeping r: got %q, want %q", uWithExtra, u1)
	}

	uOther := normalizeAvatarURL("https://cdn.example.com/avatars/123.jpg?sig=abc")
	if uOther != "https://cdn.example.com/avatars/123.jpg" {
		t.Fatalf("expected non-MAX query params stripped, got %q", uOther)
	}

	if got := normalizeAvatarURL("   "); got != "" {
		t.Fatalf("expected empty string for whitespace URL, got %q", got)
	}
}

func TestSavedMessagesAvatarIdempotent(t *testing.T) {
	resetContactTestCaches(t)
	db := initTestDB(t)
	prevUM := globalUserManager
	t.Cleanup(func() {
		globalUserManager = prevUM
		badgedMXCCache = sync.Map{}
		currentRoomAvatars = sync.Map{}
	})

	badgedMXCCache = sync.Map{}
	currentRoomAvatars = sync.Map{}

	um := NewUserManager(db)
	userMXID := id.UserID("@savedtest:test.local")
	viewerID := int64(555000)
	roomID := id.RoomID("!saved555:test.local")
	savedMXC := "mxc://test.local/EXISTING_SAVED_ICON"

	if err := db.SaveUser(&DBUser{
		MXID:        userMXID,
		MaxViewerID: viewerID,
		IsAuthed:    true,
	}); err != nil {
		t.Fatalf("SaveUser failed: %v", err)
	}
	if err := db.SavePortal(&DBPortal{
		ChatID:       viewerID,
		ReceiverMXID: userMXID,
		RoomID:       roomID,
		Title:        SavedMessagesTitle,
		Avatar:       "",
		BadgedAvatar: savedMXC,
	}); err != nil {
		t.Fatalf("SavePortal failed: %v", err)
	}

	u := um.GetUserByMXID(userMXID, false)
	if u == nil {
		t.Fatal("expected user to be loaded")
	}

	// Owner has a personal MAX avatar; checkAndUpdatePortalAvatar must not apply it to Saved Messages.
	ghostAvatars.Store(viewerID, "https://i.oneme.ru/i?r=OWNER_PERSONAL_PHOTO")
	checkAndUpdatePortalAvatar(context.Background(), nil, u, viewerID, viewerID, SavedMessagesTitle, roomID)

	if gotRaw := u.GetPortalAvatar(viewerID); gotRaw != "" {
		t.Fatalf("expected SavedMessages raw avatar to remain empty, got %q", gotRaw)
	}

	// Simulate restart (empty in-memory caches): SetBadgedRoomAvatarForce(force=false) must not re-upload.
	badgedMXCCache = sync.Map{}
	currentRoomAvatars = sync.Map{}
	SetBadgedRoomAvatarForce(context.Background(), nil, viewerID, "", SavedMessagesTitle, roomID, false)

	curVal, ok := currentRoomAvatars.Load(roomID)
	if !ok || curVal.(string) != savedMXC {
		t.Fatalf("expected existing saved MXC %q to be preserved in cache without re-upload, got %v", savedMXC, curVal)
	}
}

func TestAvatarDedupBySHA256AcrossRotatingURL(t *testing.T) {
	resetContactTestCaches(t)
	db := initTestDB(t)
	prevUM := globalUserManager
	t.Cleanup(func() {
		globalUserManager = prevUM
		badgedMXCCache = sync.Map{}
		currentRoomAvatars = sync.Map{}
	})

	badgedMXCCache = sync.Map{}
	currentRoomAvatars = sync.Map{}

	sameImageBytes := []byte("fake-stable-avatar-image-bytes-gosuslugi-v1")
	expectedHash := computeAvatarHash(sameImageBytes)

	var fetchCount atomic.Int32
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(sameImageBytes)
	}))
	defer imgSrv.Close()

	oldURL := imgSrv.URL + "/i?r=ROTATING_TOKEN_1"
	newURL := imgSrv.URL + "/i?r=ROTATING_TOKEN_2"

	um := NewUserManager(db)
	userMXID := id.UserID("@hashtest:test.local")
	viewerID := int64(700000)
	chatID := int64(700123)
	roomID := id.RoomID("!gosuslugi:test.local")
	existingMXC := "mxc://test.local/EXISTING_BADGED_MXC"

	if err := db.SaveUser(&DBUser{
		MXID:        userMXID,
		MaxViewerID: viewerID,
		IsAuthed:    true,
	}); err != nil {
		t.Fatalf("SaveUser failed: %v", err)
	}
	if err := db.SavePortal(&DBPortal{
		ChatID:       chatID,
		ReceiverMXID: userMXID,
		RoomID:       roomID,
		Title:        "Госуслуги",
		Avatar:       oldURL,
		BadgedAvatar: existingMXC,
		AvatarHash:   expectedHash,
	}); err != nil {
		t.Fatalf("SavePortal failed: %v", err)
	}

	u := um.GetUserByMXID(userMXID, false)
	if u == nil {
		t.Fatal("expected user to be loaded")
	}

	// Simulate restart (empty RAM caches) and a rotated signed ?r= URL with identical image bytes.
	// With as == nil, any attempt to upload a new MXC or send a state event will fail the test.
	badgedMXCCache = sync.Map{}
	currentRoomAvatars = sync.Map{}

	SetBadgedRoomAvatar(context.Background(), nil, chatID, newURL, "Госуслуги", roomID)

	if fetchCount.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP fetch to verify SHA-256, got %d", fetchCount.Load())
	}
	if got := u.GetPortalAvatar(chatID); got != newURL {
		t.Fatalf("expected portal Avatar URL to update to %q, got %q", newURL, got)
	}
	p, err := db.GetPortalByRoomID(roomID)
	if err != nil || p == nil {
		t.Fatalf("GetPortalByRoomID failed: %v", err)
	}
	if p.BadgedAvatar != existingMXC || p.Avatar != newURL || p.AvatarHash != expectedHash {
		t.Fatalf("unexpected DB portal state: badged=%q avatar=%q hash=%q", p.BadgedAvatar, p.Avatar, p.AvatarHash)
	}

	// Calling again with the already-saved newURL must not make any HTTP request.
	SetBadgedRoomAvatar(context.Background(), nil, chatID, newURL, "Госуслуги", roomID)
	if fetchCount.Load() != 1 {
		t.Fatalf("expected 0 extra HTTP fetches for unchanged URL, got total %d", fetchCount.Load())
	}
}

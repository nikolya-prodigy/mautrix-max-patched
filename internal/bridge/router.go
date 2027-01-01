package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

const seenMatrixEventTTL = 2 * time.Minute

var (
	toDeviceKeyMu        sync.Mutex
	toDeviceKeyCh        = make(chan struct{})
	seenMatrixEventsMu   sync.Mutex
	seenMatrixEvents     = make(map[id.EventID]time.Time)
	selfRelayedEventIDs  sync.Map // id.EventID -> bool (bridge-relayed echo events from MAX web client)
	lastVerifRequestTime sync.Map // map[string]time.Time
)

func getToDeviceKeyNotifyChan() <-chan struct{} {
	toDeviceKeyMu.Lock()
	ch := toDeviceKeyCh
	toDeviceKeyMu.Unlock()
	return ch
}

func notifyToDeviceKeyArrived() {
	toDeviceKeyMu.Lock()
	oldCh := toDeviceKeyCh
	toDeviceKeyCh = make(chan struct{})
	toDeviceKeyMu.Unlock()
	close(oldCh)
}

func markMatrixEventSeen(evtID id.EventID) bool {
	if evtID == "" {
		return false
	}
	now := time.Now()
	seenMatrixEventsMu.Lock()
	defer seenMatrixEventsMu.Unlock()
	for idKey, ts := range seenMatrixEvents {
		if now.Sub(ts) > seenMatrixEventTTL {
			delete(seenMatrixEvents, idKey)
		}
	}
	if ts, exists := seenMatrixEvents[evtID]; exists && now.Sub(ts) <= seenMatrixEventTTL {
		return true
	}
	seenMatrixEvents[evtID] = now
	return false
}

func hasRelayedMarker(evt *event.Event) bool {
	if evt == nil || evt.Content.Raw == nil {
		return false
	}
	val, ok := evt.Content.Raw[relayedMarkerKey].(bool)
	return ok && val
}

func startMatrixEventProcessors(ctx context.Context) {
	// An appservice does not run /sync. Feed the SDK device changes and
	// one-time key counts delivered by Synapse (MSC3202).
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case changes, ok := <-as.DeviceLists:
				if !ok {
					return
				}
				if changes != nil {
					cryptoHelper.Machine().HandleDeviceLists(ctx, changes, "")
				}
			case counts, ok := <-as.OTKCounts:
				if !ok {
					return
				}
				if counts != nil {
					cryptoHelper.Machine().HandleOTKCounts(ctx, counts)
				}
			}
		}
	}()
	// Process to-device events (Megolm room keys, Olm-encrypted events).
	go func() {
		log.Printf("[AS Processor] Listening on as.ToDeviceEvents channel...")
		for evt := range as.ToDeviceEvents {
			if cryptoHelper != nil && cryptoHelper.Machine() != nil {
				debugLog("[ToDevice Key Recv] Type=%s, Sender=%s", evt.Type.Type, evt.Sender)
				// Reset cached Parsed before ParseRaw to avoid "content is already parsed" errors.
				evt.Content.Parsed = nil
				var parseErr error
				switch evt.Type.Type {
				case "m.room.encrypted", "m.to_device.encrypted", "m.encrypted", "m.olm.v1.curve25519-aes-sha2":
					evt.Type = event.ToDeviceEncrypted
					parseErr = evt.Content.ParseRaw(event.ToDeviceEncrypted)
				case "m.room_key":
					evt.Type = event.ToDeviceRoomKey
					parseErr = evt.Content.ParseRaw(event.ToDeviceRoomKey)
				case "m.room_key_request":
					evt.Type = event.ToDeviceRoomKeyRequest
					parseErr = evt.Content.ParseRaw(event.ToDeviceRoomKeyRequest)
					debugLog("[Key Request Recv] Sender=%s requested room key!", evt.Sender)
				case "m.key.verification.request":
					evt.Type = event.ToDeviceVerificationRequest
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationRequest)
				case "m.key.verification.ready":
					evt.Type = event.ToDeviceVerificationReady
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationReady)
				case "m.key.verification.start":
					evt.Type = event.ToDeviceVerificationStart
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationStart)
				case "m.key.verification.accept":
					evt.Type = event.ToDeviceVerificationAccept
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationAccept)
				case "m.key.verification.key":
					evt.Type = event.ToDeviceVerificationKey
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationKey)
				case "m.key.verification.mac":
					evt.Type = event.ToDeviceVerificationMAC
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationMAC)
				case "m.key.verification.done":
					evt.Type = event.ToDeviceVerificationDone
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationDone)
				case "m.key.verification.cancel":
					evt.Type = event.ToDeviceVerificationCancel
					parseErr = evt.Content.ParseRaw(event.ToDeviceVerificationCancel)
				default:
					parseErr = evt.Content.ParseRaw(evt.Type)
				}
				if parseErr != nil {
					log.Printf("[ToDevice ParseRaw Error] Type=%s Sender=%s: %v", evt.Type.Type, evt.Sender, parseErr)
				}
				// CryptoHelper.Init registers the Olm machine on the extensible
				// syncer. Dispatch exactly once and only for this bot device.
				if botClient == nil || (evt.ToUserID != "" && evt.ToUserID != botClient.UserID) || (evt.ToDeviceID != "" && evt.ToDeviceID != "*" && evt.ToDeviceID != botClient.DeviceID) {
					continue
				}
				if _, ok := botClient.Syncer.(mautrix.ExtensibleSyncer); ok {
					evtCopy := *evt
					evtCopy.Content.Parsed = nil
					_ = botClient.Syncer.ProcessResponse(ctx, &mautrix.RespSync{
						ToDevice: mautrix.SyncEventsList{Events: []*event.Event{&evtCopy}},
					}, "")
				} else {
					cryptoHelper.Machine().HandleToDeviceEvent(ctx, evt)
				}

				// Wake goroutines waiting for session keys via to-device events.
				switch evt.Type.Type {
				case event.ToDeviceEncrypted.Type,
					event.ToDeviceRoomKey.Type,
					"m.room.encrypted",
					"m.to_device.encrypted",
					"m.encrypted",
					"m.olm.v1.curve25519-aes-sha2",
					"m.room_key",
					"m.forwarded_room_key":
					notifyToDeviceKeyArrived()
				}
			}
		}
	}()

	// Process room timeline and ephemeral events.
	go func() {
		log.Printf("[AS Processor] Listening on as.Events channel...")
		for evt := range as.Events {
			processSingleMatrixEvent(ctx, evt)
		}
	}()
}
func processSingleMatrixEvent(ctx context.Context, evt *event.Event) {
	if AppConfig.Bridge.Encryption.Require && (evt.Type.Type == event.EventMessage.Type || evt.Type.Type == event.EventSticker.Type) {
		return
	}
	botMXID := string(as.BotMXID())

	// Ignore events from the bridge bot and virtual ghost users to prevent relay loops.
	if string(evt.Sender) == botMXID {
		return
	}
	if strings.HasPrefix(string(evt.Sender), "@max_") && strings.Contains(string(evt.Sender), ":"+as.HomeserverDomain) {
		return
	}

	// Deduplicate Matrix event redeliveries by EventID within TTL.
	if markMatrixEventSeen(evt.ID) {
		return
	}

	// Ignore events relayed by the bridge itself.
	if _, isRelayed := selfRelayedEventIDs.LoadAndDelete(evt.ID); isRelayed || hasRelayedMarker(evt) {
		log.Printf("[Relay Loop Filter] Skipped event %s (relayed by bridge)", evt.ID)
		return
	}
	if evt.ID != "" && getMaxMsgIDForEventID(evt.ID) != 0 {
		log.Printf("[Relay Loop Filter] Skipped event %s (already mapped to MAX MsgID=%d)", evt.ID, getMaxMsgIDForEventID(evt.ID))
		return
	}

	debugLog("[AS Raw Event] RoomID=%s, Type=%s, Sender=%s", evt.RoomID, evt.Type.Type, evt.Sender)

	if handleMatrixMembership(ctx, evt) {
		return
	}

	// Handle ephemeral events (m.receipt, m.typing) which have no evt.Sender.
	if evt.Type.Type == event.EphemeralEventReceipt.Type || evt.Type.Type == "m.receipt" {
		targetChatID, ok := findChatIDForRoom(evt.RoomID)
		if ok && targetChatID != 0 {
			evt.Content.ParseRaw(event.EphemeralEventReceipt)
			if receipts, ok := evt.Content.Parsed.(*event.ReceiptEventContent); ok && receipts != nil {
				for eventID, receiptMap := range *receipts {
					for _, userReceipts := range receiptMap {
						for uID := range userReceipts {
							if HasPermission(uID, PermissionUser) {
								receiptUser := globalUserManager.GetUserByMXID(uID, false)
								handleOutgoingMatrixReadReceipt(ctx, receiptUser, evt.RoomID, targetChatID, eventID)
							}
						}
					}
				}
			}
		}
		return
	}

	if evt.Type.Type == event.EphemeralEventTyping.Type || evt.Type.Type == "m.typing" {
		targetChatID, ok := findChatIDForRoom(evt.RoomID)
		if ok && targetChatID != 0 {
			handleOutgoingMatrixTyping(ctx, evt, targetChatID)
		}
		return
	}

	if !HasPermission(evt.Sender, PermissionUser) {
		return
	}

	user := globalUserManager.GetUserByMXID(evt.Sender, true)
	if user == nil {
		return
	}

	var targetChatID int64
	var hasChat bool
	var isControlRoom bool

	if evt.RoomID == "" {
		return
	}

	user.mu.RLock()
	if user.ControlRoomID != "" && evt.RoomID == user.ControlRoomID {
		isControlRoom = true
	}
	for cid, rid := range user.PortalRooms {
		if rid == evt.RoomID {
			if AppConfig.Sync.ManualPortals && user.PortalIgnored[cid] {
				user.mu.RUnlock()
				return
			}
			targetChatID = cid
			hasChat = true
			break
		}
	}
	user.mu.RUnlock()

	if !hasChat && !isControlRoom {
		portal, err := globalDB.GetPortalByRoomID(evt.RoomID)
		if AppConfig.Sync.IsolateContacts && (err != nil || (portal != nil && (portal.ReceiverMXID != user.MXID || portal.Ignored))) {
			return
		}
		if err == nil && portal != nil {
			targetChatID = portal.ChatID
			hasChat = true
		} else if !AppConfig.Bridge.Encryption.Require {
			// Check whether the room is a 1-on-1 DM between the user and the bridge bot.
			members, errMem := as.BotIntent().JoinedMembers(ctx, evt.RoomID)
			isDirectChat := false
			if errMem == nil && members != nil {
				if len(members.Joined) <= 2 {
					_, userInRoom := members.Joined[evt.Sender]
					_, botInRoom := members.Joined[as.BotMXID()]
					if userInRoom && botInRoom {
						isDirectChat = true
					}
				}
			}
			if isDirectChat {
				isControlRoom = true
				shouldUpdatePrimary := false
				user.mu.Lock()
				if user.ControlRoomID == "" {
					shouldUpdatePrimary = true
				} else if user.ControlRoomID != evt.RoomID {
					curEncrypted := isRoomEncrypted(ctx, evt.RoomID)
					oldEncrypted := isRoomEncrypted(ctx, user.ControlRoomID)
					if curEncrypted && !oldEncrypted {
						log.Printf("[Control Room Upgrade] Upgrading user %s ControlRoomID from unencrypted %s to encrypted %s", user.MXID, user.ControlRoomID, evt.RoomID)
						shouldUpdatePrimary = true
					}
				}
				if shouldUpdatePrimary {
					user.ControlRoomID = evt.RoomID
				}
				user.mu.Unlock()

				if shouldUpdatePrimary {
					_ = user.SaveToDB()
				}
			}
		}
	}

	if !hasChat && !isControlRoom {
		return
	}

	if hasChat && evt.StateKey != nil && (evt.Type.Type == rtcMember.Type || evt.Type.Type == "m.call.member" || evt.Type.Type == "io.element.call.member") {
		user.markPortalAnswer(evt)
		return
	}
	if string(evt.Sender) != botMXID {
		_ = as.BotIntent().EnsureJoined(ctx, evt.RoomID)
	}

	if evt.Type.Type == event.EventEncrypted.Type && cryptoHelper != nil && cryptoHelper.Machine() != nil {
		AutoTrustDevices(ctx, evt.Sender)
		evt.Content.ParseRaw(event.EventEncrypted)
		decrypted, err := cryptoHelper.Decrypt(ctx, evt)
		if err != nil {
			if errors.Is(err, crypto.ErrDuplicateMessageIndex) || strings.Contains(err.Error(), "duplicate megolm message index") {
				debugLog("[E2EE Decrypt Duplicate] Event %s already decrypted, skipping duplicate", evt.ID)
				return
			}
			debugLog("[E2EE Decrypt 1st Attempt Failed] Room=%s, Sender=%s: %v", evt.RoomID, evt.Sender, err)
			var encContent event.EncryptedEventContent
			if evt.Content.Raw != nil {
				rawJSON, _ := json.Marshal(evt.Content.Raw)
				_ = json.Unmarshal(rawJSON, &encContent)
			}
			if encContent.SessionID != "" {
				notifyCh := getToDeviceKeyNotifyChan()
				_, _ = cryptoHelper.Machine().FetchKeys(ctx, []id.UserID{evt.Sender}, true)
				cryptoHelper.RequestSession(ctx, evt.RoomID, encContent.SenderKey, encContent.SessionID, evt.Sender, encContent.DeviceID)
				if encContent.DeviceID != "" {
					cryptoHelper.RequestSession(ctx, evt.RoomID, encContent.SenderKey, encContent.SessionID, evt.Sender, "")
				}

				var retryDecrypted *event.Event
				var retryErr error
				retryTimer := time.NewTimer(5 * time.Second)
				retryStart := time.Now()
			retryLoop:
				for {
					curNotifyCh := notifyCh
					retryDecrypted, retryErr = cryptoHelper.Decrypt(ctx, evt)
					if retryErr == nil && retryDecrypted != nil {
						log.Printf("[E2EE Decrypt Retry SUCCESS] Decrypted event %s after %v!", evt.ID, time.Since(retryStart))
						decrypted = retryDecrypted
						break retryLoop
					}
					if errors.Is(retryErr, crypto.ErrDuplicateMessageIndex) || (retryErr != nil && strings.Contains(retryErr.Error(), "duplicate megolm message index")) {
						debugLog("[E2EE Decrypt Duplicate] Event %s already decrypted during retry loop, skipping duplicate", evt.ID)
						retryTimer.Stop()
						return
					}
					select {
					case <-curNotifyCh:
						notifyCh = getToDeviceKeyNotifyChan()
					case <-retryTimer.C:
						break retryLoop
					case <-ctx.Done():
						retryTimer.Stop()
						return
					}
				}
				retryTimer.Stop()

				if decrypted == nil {
					log.Printf("[E2EE Decrypt Retry Failed] Room=%s SessionID=%s: %v", evt.RoomID, encContent.SessionID, retryErr)

					var shouldStartVerif bool = true
					verifKey := fmt.Sprintf("%s:%s", evt.RoomID, evt.Sender)
					if last, ok := lastVerifRequestTime.Load(verifKey); ok {
						if time.Since(last.(time.Time)) < 2*time.Minute {
							shouldStartVerif = false
						}
					}
					if shouldStartVerif && verifStore != nil && encContent.DeviceID != "" {
						if existingTxn, errTxn := verifStore.FindVerificationTransactionForUserDevice(ctx, evt.Sender, encContent.DeviceID); errTxn == nil && existingTxn.TransactionID != "" {
							log.Printf("[Auto-Verification] Active transaction %s already exists with %s (%s), skipping new request", existingTxn.TransactionID, evt.Sender, encContent.DeviceID)
							shouldStartVerif = false
						}
					}

					if shouldStartVerif && verifHelper != nil {
						lastVerifRequestTime.Store(verifKey, time.Now())
						log.Printf("[Auto-Verification] Starting to-device verification with sender %s...", evt.Sender)
						txnID, errVerif := verifHelper.StartVerification(ctx, evt.Sender)
						if errVerif != nil {
							log.Printf("[Auto-Verification Error] StartVerification for %s: %v", evt.Sender, errVerif)
						} else {
							log.Printf("[Auto-Verification SUCCESS] Sent to-device verification request %s to %s!", txnID, evt.Sender)
						}
					}

					var shouldSendNotice bool = true
					if last, ok := lastNoticeTime.Load(evt.RoomID); ok {
						if time.Since(last.(time.Time)) < 60*time.Second {
							shouldSendNotice = false
						}
					}
					if shouldSendNotice {
						lastNoticeTime.Store(evt.RoomID, time.Now())
						msgHTML := "<b>Не удалось расшифровать сообщение</b> (Element не передал ключи шифрования).<br/><br/>" +
							"На ваше устройство отправлен запрос на верификацию ключей — пожалуйста, подтвердите его (нажмите «Они совпадают»).<br/><br/>" +
							"<i>Если запрос не появился автоматически:</i><br/>" +
							"1. Нажмите на аватарку бота вверху чата -> <b>«Профиль»</b>.<br/>" +
							"2. Нажмите <b>«Подтвердить пользователя»</b>.<br/>" +
							"3. После подтверждения отправьте команду повторно."
						sendEncryptedNotice(ctx, evt.RoomID, msgHTML)
					}
					return
				}
			} else {
				log.Printf("[E2EE Decrypt Failed] Room=%s (no SessionID): %v", evt.RoomID, err)
				return
			}
		}
		if decrypted != nil {
			evt = decrypted
			if hasRelayedMarker(evt) {
				log.Printf("[Relay Loop Filter] Skipped decrypted event %s (net.mautrix.max.relayed)", evt.ID)
				return
			}
			debugLog("[Decrypted Event] EventID=%s, Type=%s", evt.ID, evt.Type.Type)
		}
		evt.Content.ParseRaw(evt.Type)
	}

	if hasChat && evt.Type.Type == "org.matrix.msc4310.rtc.decline" {
		if user.observePortalDecline(evt, targetChatID) {
			callProbeLog.Print("portal_decline=observed")
		}
		return
	}

	// Handle In-Room Key Verification (MSC2241) events (unencrypted or decrypted)
	if isVerificationEvent(evt) {
		handleInRoomVerificationEvent(ctx, evt)
		return
	}

	// Handle Matrix pinned events (m.room.pinned_events)
	if (evt.Type == event.StatePinnedEvents || evt.Type.Type == "m.room.pinned_events") && hasChat {
		handleOutgoingMatrixPinnedEvents(ctx, user, evt, targetChatID)
		return
	}

	// Handle Matrix reactions (m.reaction)
	if evt.Type.Type == event.EventReaction.Type || evt.Type.Type == "m.reaction" {
		if hasChat {
			evt.Content.ParseRaw(event.EventReaction)
			if reactionContent, ok := evt.Content.Parsed.(*event.ReactionEventContent); ok && reactionContent != nil {
				targetEventID := reactionContent.RelatesTo.EventID
				emojiKey := reactionContent.RelatesTo.Key
				if reactionContent.RelatesTo.Type == event.RelAnnotation && handleButtonReaction(ctx, user, evt, targetChatID, targetEventID, emojiKey) {
					return
				}
				handleOutgoingMatrixReaction(ctx, user, evt.RoomID, targetChatID, targetEventID, emojiKey, evt.ID)
			} else if evt.Content.Raw != nil {
				if relatesTo, ok := evt.Content.Raw["m.relates_to"].(map[string]interface{}); ok {
					targetEvtIDStr, _ := relatesTo["event_id"].(string)
					emojiKey, _ := relatesTo["key"].(string)
					if targetEvtIDStr != "" && emojiKey != "" {
						if relatesTo["rel_type"] == "m.annotation" && handleButtonReaction(ctx, user, evt, targetChatID, id.EventID(targetEvtIDStr), emojiKey) {
							return
						}
						handleOutgoingMatrixReaction(ctx, user, evt.RoomID, targetChatID, id.EventID(targetEvtIDStr), emojiKey, evt.ID)
					}
				}
			}
		}
		return
	}

	// Handle Matrix reaction removal / redactions (m.room.redaction)
	if evt.Type.Type == event.EventRedaction.Type || evt.Type.Type == "m.room.redaction" {
		if hasChat {
			evt.Content.ParseRaw(event.EventRedaction)
			if redactionContent, ok := evt.Content.Parsed.(*event.RedactionEventContent); ok && redactionContent != nil {
				redactEventID := redactionContent.Redacts
				handleOutgoingMatrixRedaction(ctx, user, evt.RoomID, targetChatID, redactEventID)
			} else if evt.Content.Raw != nil {
				if redacts, ok := evt.Content.Raw["redacts"].(string); ok && redacts != "" {
					handleOutgoingMatrixRedaction(ctx, user, evt.RoomID, targetChatID, id.EventID(redacts))
				}
			}
		}
		return
	}

	if AppConfig.Bridge.Encryption.Require {
		// Never interpret arbitrary event bodies as login codes or commands.
		if evt.Type.Type != event.EventMessage.Type && evt.Type.Type != event.EventSticker.Type {
			return
		}
		owner, err := requiredRoomRecipient(ctx, evt.RoomID)
		if err != nil || owner != evt.Sender {
			return
		}
	}

	// Also handle plain-text m.room.message events (unencrypted rooms)
	if evt.Type.Type == event.EventMessage.Type || evt.Type.Type == "m.sticker" {
		evt.Content.ParseRaw(evt.Type)
	}

	var body string
	if msgContent, ok := evt.Content.Parsed.(*event.MessageEventContent); ok && msgContent != nil {
		if msgContent.NewContent != nil && msgContent.NewContent.Body != "" {
			body = strings.TrimSpace(msgContent.NewContent.Body)
		} else {
			body = strings.TrimSpace(msgContent.Body)
		}
	}
	if evt.Content.Raw != nil {
		if newContent, ok := evt.Content.Raw["m.new_content"].(map[string]interface{}); ok {
			if newBody, ok := newContent["body"].(string); ok && newBody != "" {
				body = strings.TrimSpace(newBody)
			}
		}
	}
	if body == "" {
		if msgContent := evt.Content.AsMessage(); msgContent != nil {
			body = strings.TrimSpace(msgContent.Body)
		}
	}
	if body == "" && evt.Content.Raw != nil {
		if rawBody, ok := evt.Content.Raw["body"].(string); ok {
			body = strings.TrimSpace(rawBody)
		}
	}
	if strings.HasPrefix(body, "* ") {
		body = strings.TrimPrefix(body, "* ")
	}

	if handleAudioProbe(ctx, user, evt, body) || handleCallDecline(ctx, user, evt, body) {
		return
	}

	// Handle Matrix location (m.location or geo:lat,lon)
	if hasChat && handleOutgoingMatrixLocation(ctx, user, evt, targetChatID, body) {
		return
	}

	if body != "" {
		debugLog("[AS Event] Room=%s, Sender=%s", evt.RoomID, evt.Sender)
	}

	var mxcURL id.ContentURIString
	var isImage bool
	var isFile bool
	var fileName string
	var encFile *attachment.EncryptedFile
	if msgContent, ok := evt.Content.Parsed.(*event.MessageEventContent); ok && msgContent != nil {
		ext := strings.ToLower(filepath.Ext(msgContent.Body))
		isImgExt := ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".gif" || ext == ".heic"
		if msgContent.MsgType == event.MsgImage || evt.Type.Type == "m.sticker" || (msgContent.MsgType == event.MsgFile && isImgExt) {
			isImage = true
			mxcURL = msgContent.URL
			if mxcURL == "" && msgContent.File != nil {
				mxcURL = msgContent.File.URL
				encFile = &msgContent.File.EncryptedFile
			}
		} else if msgContent.MsgType == event.MsgFile || msgContent.MsgType == event.MsgAudio || msgContent.MsgType == event.MsgVideo {
			isFile = true
			fileName = msgContent.Body
			mxcURL = msgContent.URL
			if msgContent.File != nil && msgContent.File.URL != "" {
				mxcURL = msgContent.File.URL
				encFile = &msgContent.File.EncryptedFile
			}
		}
	} else if evt.Type.Type == "m.sticker" && evt.Content.Raw != nil {
		isImage = true
		if urlStr, ok := evt.Content.Raw["url"].(string); ok {
			mxcURL = id.ContentURIString(urlStr)
		}
	}

	if mxcURL == "" && evt.Content.Raw != nil {
		if fileMap, ok := evt.Content.Raw["file"].(map[string]interface{}); ok && fileMap != nil {
			if urlStr, ok := fileMap["url"].(string); ok && urlStr != "" {
				mxcURL = id.ContentURIString(urlStr)
				msgType, _ := evt.Content.Raw["msgtype"].(string)
				isFile = msgType == "m.audio" || msgType == "m.file" || msgType == "m.video"
				isImage = !isFile
				if fileBytes, err := json.Marshal(fileMap); err == nil {
					var ef attachment.EncryptedFile
					if err := json.Unmarshal(fileBytes, &ef); err == nil {
						encFile = &ef
						log.Printf("[Raw Evt Parse] Extracted EncryptedFile from raw content map")
					}
				}
			}
		} else if urlStr, ok := evt.Content.Raw["url"].(string); ok && urlStr != "" {
			mxcURL = id.ContentURIString(urlStr)
			msgType, _ := evt.Content.Raw["msgtype"].(string)
			if msgType == "m.image" || evt.Type.Type == "m.sticker" {
				isImage = true
			} else {
				isFile = true
			}
		}
	}

	// Control commands without a '!' prefix only run in the user's control room/DM (!hasChat).
	if isControlRoom && !hasChat {
		if isImage && IsWaitingForRegistrationAvatar(evt.Sender) {
			go func(sender id.UserID, mediaURI id.ContentURIString, ef *attachment.EncryptedFile, rID id.RoomID) {
				if HandleRegistrationAvatarMessage(context.Background(), sender, mediaURI, ef) {
					sendEncryptedNotice(context.Background(), rID, "Фото профиля получено, загружаем в MAX...")
				} else {
					sendEncryptedNotice(context.Background(), rID, "Не удалось обработать изображение для аватара.")
				}
			}(evt.Sender, mxcURL, encFile, evt.RoomID)
			return
		}

		if handleControlRoomCommands(ctx, user, evt, body) {
			return
		}

		cleanCmd := strings.TrimSpace(body)
		if cleanCmd != "" {
			user.mu.RLock()
			isAuthed := user.IsAuthed
			user.mu.RUnlock()

			if !isAuthed {
				sendEncryptedNotice(ctx, evt.RoomID, "Неизвестная команда.<br/><br/>Для подключения к MAX отправьте команду:<br/><code>вход +7XXXXXXXXXX</code> со своим номером телефона.<br/><br/>Для справки введите <code>помощь</code>.")
			} else {
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("Неизвестная команда: <code>%s</code><br/><br/>Введите <code>помощь</code> для просмотра списка доступных команд.", html.EscapeString(cleanCmd)))
			}
			return
		}
	}

	if hasChat {
		if isMaxSystemBotChatIDForUser(user, targetChatID) {
			if body != "" || isImage || isFile {
				sendEncryptedNotice(ctx, evt.RoomID, "Комната системных уведомлений MAX работает в режиме «Только чтение». Отправка сообщений в этот чат не поддерживается.")
			}
			return
		}

		user.mu.RLock()
		isAuthed := user.IsAuthed
		user.mu.RUnlock()

		if !isImage && !isFile && strings.EqualFold(strings.TrimSpace(cleanMatrixReplyBody(body)), "!доставка") {
			if AppConfig.Sync.OutboxTTLSeconds > 0 {
				sendEncryptedNotice(ctx, evt.RoomID, user.deliveryStatus(evt.RoomID, targetChatID, extractMatrixReplyTarget(evt)))
			} else {
				sendEncryptedNotice(ctx, evt.RoomID, "Отчёты об отправке отключены.")
			}
			return
		}
		if handleButtonCommand(ctx, user, evt, targetChatID, body) {
			return
		}

		// If the Matrix user is not logged in to MAX, redact the unsent portal message
		// and notify them in their control DM.
		if !isAuthed {
			if evt.ID != "" && evt.RoomID != "" && as != nil {
				_, _ = as.BotIntent().RedactEvent(ctx, evt.RoomID, evt.ID, mautrix.ReqRedact{
					Reason: "Пользователь не авторизован в MAX",
				})
			}
			ctrlRoom := user.EnsureControlRoom(ctx)
			if ctrlRoom != "" {
				_, detail := user.sessionStatus()
				sendEncryptedNotice(ctx, ctrlRoom, "<b>Сообщение не отправлено в MAX.</b><br/>"+detail)
			}
			return
		}

		if evt.ID != "" && user != nil {
			user.mu.Lock()
			if user.PortalLastEvent == nil {
				user.PortalLastEvent = make(map[int64]id.EventID)
			}
			user.PortalLastEvent[targetChatID] = evt.ID
			user.mu.Unlock()
		}

		if isImage && mxcURL != "" {
			handleOutgoingMatrixImage(ctx, user, evt, targetChatID, mxcURL, body, encFile)
			return
		}

		if isFile && mxcURL != "" {
			handleOutgoingMatrixFile(ctx, user, evt, targetChatID, mxcURL, fileName, encFile)
			return
		}

		handleOutgoingMatrixMessage(ctx, user, evt, targetChatID, isControlRoom, body)
	}
}

func findChatIDForRoom(roomID id.RoomID) (int64, bool) {
	if roomID == "" {
		return 0, false
	}
	if globalUserManager != nil {
		for _, u := range globalUserManager.GetAllUsers() {
			u.mu.RLock()
			for cid, rid := range u.PortalRooms {
				if rid == roomID {
					u.mu.RUnlock()
					return cid, true
				}
			}
			u.mu.RUnlock()
		}
	}
	if globalDB != nil {
		if portal, err := globalDB.GetPortalByRoomID(roomID); err == nil && portal != nil {
			return portal.ChatID, true
		}
	}
	return 0, false
}

func handleOutgoingMatrixReadReceipt(ctx context.Context, user *User, roomID id.RoomID, targetChatID int64, eventID id.EventID) {
	var client *maxgo.Client
	if user != nil && user.MaxClient != nil && user.MaxClient.IsConnected() {
		client = user.MaxClient
	}
	if client == nil || !client.IsConnected() {
		return
	}

	maxMsgID := getMaxMsgIDForEventID(eventID)
	// If eventID points to a non-message Matrix event (e.g. m.room.member), fall back to the latest MAX message in the room.
	if maxMsgID == 0 && user != nil {
		user.mu.RLock()
		maxMsgID = user.PortalLastMsgID[targetChatID]
		user.mu.RUnlock()
	}
	if maxMsgID == 0 && globalDB != nil && roomID != "" {
		if portal, err := globalDB.GetPortalByRoomID(roomID); err == nil && portal != nil {
			maxMsgID = portal.LastMsgID
		}
	}
	if maxMsgID == 0 {
		return
	}

	err := client.ReadMessage(targetChatID, maxMsgID)
	if err != nil {
		log.Printf("[Matrix -> MAX Relay] ReadMessage error for ChatID=%d MsgID=%d: %v", targetChatID, maxMsgID, err)
	} else {
		log.Printf("[Matrix -> MAX Relay] ReadMessage for ChatID=%d MsgID=%d (event=%s)", targetChatID, maxMsgID, eventID)
	}
}

package bridge

import (
	"context"
	"fmt"
	"sync"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func initialEncryptionState() []*event.Event {
	if !AppConfig.Bridge.Encryption.Default {
		return nil
	}
	return []*event.Event{{
		Type: event.StateEncryption, StateKey: ptr(""),
		Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}},
	}}
}

var encryptedSendLocks, readyEncryptedRooms sync.Map

// A control room and a portal must each have exactly one durable owner.
// Never infer that owner from the last person remaining in the room.
func (d *Database) uniqueRoomOwner(ctx context.Context, room id.RoomID) (id.UserID, error) {
	if d == nil || room == "" {
		return "", fmt.Errorf("unbound Matrix room")
	}
	var owner id.UserID
	err := d.db.QueryRowContext(ctx, `SELECT MIN(owner) FROM (
        SELECT mxid AS owner FROM users WHERE control_room_id=$1
        UNION ALL
        SELECT receiver_mxid AS owner FROM portals WHERE room_id=$1 AND NOT ignored
    ) AS bindings HAVING COUNT(*)=1`, room).Scan(&owner)
	if err != nil {
		return "", fmt.Errorf("cannot determine unique Matrix room owner: %w", err)
	}
	return owner, nil
}

func requiredRoomRecipient(ctx context.Context, room id.RoomID) (id.UserID, error) {
	cli := as.BotClient()
	var state event.EncryptionEventContent
	if err := as.BotIntent().StateEvent(ctx, room, event.StateEncryption, "", &state); err != nil {
		return "", fmt.Errorf("read encryption state: %w", err)
	}
	if state.Algorithm != id.AlgorithmMegolmV1 {
		return "", fmt.Errorf("room requires Megolm")
	}
	// CryptoHelper shares new sessions with joined and invited members in
	// the state store. Refresh it before sending, including for new portals.
	if _, err := cli.Members(ctx, room); err != nil {
		return "", fmt.Errorf("refresh recipients: %w", err)
	}
	members, err := cli.StateStore.GetRoomJoinedOrInvitedMembers(ctx, room)
	if err != nil {
		return "", err
	}
	owner, err := globalDB.uniqueRoomOwner(ctx, room)
	if err != nil {
		return "", err
	}
	var recipient id.UserID
	for _, uid := range members {
		if uid == as.BotMXID() || (uid.Homeserver() == as.HomeserverDomain && parseGhostTargetID(uid) != 0) {
			continue
		}
		if recipient != "" || owner != uid {
			return "", fmt.Errorf("unexpected Matrix recipient")
		}
		recipient = uid
	}
	if recipient == "" {
		return "", fmt.Errorf("missing Matrix recipient")
	}
	return recipient, nil
}

// Encrypt explicitly so that missing room
// state or an SDK error can never turn a required send into a plaintext send.
func sendRequiredEvent(ctx context.Context, room id.RoomID, typ event.Type, content any, ts int64) (*mautrix.RespSendEvent, error) {
	return sendRequiredAs(ctx, nil, room, typ, content, ts)
}

func sendRequiredAs(ctx context.Context, intent *appservice.IntentAPI, room id.RoomID, typ event.Type, content any, ts int64) (*mautrix.RespSendEvent, error) {
	cli := as.BotClient()
	if cli.Crypto == nil || cli.StateStore == nil {
		return nil, fmt.Errorf("Matrix encryption unavailable")
	}
	unlock := acquireKeyedMutex(&encryptedSendLocks, string(room))
	defer unlock()
	recipient, err := requiredRoomRecipient(ctx, room)
	if err != nil {
		return nil, err
	}
	sender := encryptedSender(room, recipient, intent)
	if sender.UserID != as.BotMXID() && !cli.StateStore.IsInRoom(ctx, room, sender.UserID) {
		senderProfiles.Delete(portalSender{room, sender.UserID})
		return nil, fmt.Errorf("portal sender no longer joined")
	}
	if sender.UserID != as.BotMXID() && AppConfig.Bridge.Encryption.signedContact(room, recipient, sender.UserID) {
		enc, err := encryptAsSender(ctx, room, recipient, sender.UserID, typ, content)
		if err != nil {
			return nil, err
		}
		if enc == nil || enc.Algorithm != id.AlgorithmMegolmV1 || len(enc.MegolmCiphertext) == 0 {
			return nil, fmt.Errorf("missing signed sender ciphertext")
		}
		return sender.SendMessageEvent(ctx, room, event.EventEncrypted, enc, mautrix.ReqSendEvent{Timestamp: ts})
	}
	// The persistent crypto store outlives the in-memory membership cache.
	// Refresh devices and start a fresh outbound session on first use after
	// restart, even if a device update arrived before members were loaded.
	if _, ok := readyEncryptedRooms.Load(room); !ok {
		if cryptoHelper == nil || cryptoHelper.Machine() == nil {
			return nil, fmt.Errorf("missing bot device")
		}
		machine := cryptoHelper.Machine()
		devices, err := machine.FetchKeys(ctx, []id.UserID{recipient}, true)
		if err != nil {
			return nil, err
		}
		if len(devices[recipient]) == 0 {
			return nil, fmt.Errorf("no Matrix devices for recipient")
		}
		if err = machine.CryptoStore.RemoveOutboundGroupSession(ctx, room); err != nil {
			return nil, err
		}
		readyEncryptedRooms.Store(room, true)
	}
	var enc *event.EncryptedEventContent
	// The default helper shares with every joined device. When sender devices
	// are enabled, only the room owner needs the bot's outgoing session.
	cfg := AppConfig.Bridge.Encryption
	var ownerOnly bool
	if cryptoHelper != nil && sender.UserID == as.BotMXID() {
		ownerOnly, err = cfg.ownerOnlyPortal(ctx, room, recipient)
		if err != nil {
			return nil, fmt.Errorf("read encrypted portal scope: %w", err)
		}
	}
	if ownerOnly {
		enc, err = encryptForOwner(ctx, cryptoHelper.Machine(), room, recipient, typ, content)
	} else {
		enc, err = cli.Crypto.Encrypt(ctx, room, typ, content)
	}
	if err != nil {
		return nil, fmt.Errorf("encrypt event: %w", err)
	}
	if enc == nil || enc.Algorithm != id.AlgorithmMegolmV1 || len(enc.MegolmCiphertext) == 0 {
		return nil, fmt.Errorf("missing Megolm ciphertext")
	}
	return sender.SendMessageEvent(ctx, room, event.EventEncrypted, enc, mautrix.ReqSendEvent{Timestamp: ts})
}

func uploadRelayMedia(ctx context.Context, data []byte, mime string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	var file *attachment.EncryptedFile
	if AppConfig.Bridge.Encryption.Require {
		file = attachment.NewEncryptedFile()
		data = file.Encrypt(data)
		mime = "application/octet-stream"
	}
	resp, err := as.BotIntent().UploadBytes(ctx, data, mime)
	if err != nil {
		return "", nil, err
	}
	if resp == nil || resp.ContentURI.IsEmpty() {
		return "", nil, fmt.Errorf("missing Matrix media URI")
	}
	url := resp.ContentURI.CUString()
	if file != nil {
		return "", &event.EncryptedFileInfo{EncryptedFile: *file, URL: url}, nil
	}
	return url, nil, nil
}

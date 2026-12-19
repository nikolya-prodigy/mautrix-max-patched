package bridge

import (
	"context"
	"fmt"

	"maunium.net/go/mautrix"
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

// Only the bot has a Matrix device. Encrypt explicitly so that missing room
// state or an SDK error can never turn a required send into a plaintext send.
func sendRequiredEvent(ctx context.Context, room id.RoomID, typ event.Type, content any, ts int64) (*mautrix.RespSendEvent, error) {
	cli := as.BotClient()
	if cli.Crypto == nil || cli.StateStore == nil {
		return nil, fmt.Errorf("Matrix encryption unavailable")
	}
	var state event.EncryptionEventContent
	if err := as.BotIntent().StateEvent(ctx, room, event.StateEncryption, "", &state); err != nil {
		return nil, fmt.Errorf("read encryption state: %w", err)
	}
	if state.Algorithm != id.AlgorithmMegolmV1 {
		return nil, fmt.Errorf("room requires Megolm")
	}
	// CryptoHelper shares new sessions with joined and invited members in
	// the state store. Refresh it before sending, including for new portals.
	if _, err := cli.Members(ctx, room); err != nil {
		return nil, fmt.Errorf("refresh recipients: %w", err)
	}
	members, err := cli.StateStore.GetRoomJoinedOrInvitedMembers(ctx, room)
	if err != nil {
		return nil, err
	}
	owner := findUserByRoomID(room)
	var recipient id.UserID
	for _, uid := range members {
		if uid == as.BotMXID() || (uid.Homeserver() == as.HomeserverDomain && parseGhostTargetID(uid) != 0) {
			continue
		}
		if recipient != "" || (owner != nil && owner.MXID != uid) {
			return nil, fmt.Errorf("unexpected Matrix recipient")
		}
		recipient = uid
	}
	if recipient == "" {
		return nil, fmt.Errorf("missing Matrix recipient")
	}
	enc, err := cli.Crypto.Encrypt(ctx, room, typ, content)
	if err != nil {
		return nil, fmt.Errorf("encrypt event: %w", err)
	}
	if enc == nil || enc.Algorithm != id.AlgorithmMegolmV1 || len(enc.MegolmCiphertext) == 0 {
		return nil, fmt.Errorf("missing Megolm ciphertext")
	}
	return as.BotIntent().SendMessageEvent(ctx, room, event.EventEncrypted, enc, mautrix.ReqSendEvent{Timestamp: ts})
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

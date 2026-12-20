package bridge

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var cryptoHelper *cryptohelper.CryptoHelper
var lastNoticeTime sync.Map
var crossSigningMu sync.Mutex

func AutoTrustDevices(ctx context.Context, targetUsers ...id.UserID) {
	if AppConfig.Bridge.Encryption.Require {
		return
	}
	if cryptoHelper == nil || cryptoHelper.Machine() == nil {
		return
	}
	botMXID := as.BotMXID()
	userMap := make(map[id.UserID]bool)
	userMap[botMXID] = true
	if admin := GetAdminMXID(); admin != "" {
		userMap[admin] = true
	}
	for _, u := range targetUsers {
		if u != "" {
			userMap[u] = true
		}
	}
	if globalUserManager != nil {
		globalUserManager.mu.RLock()
		for mxid := range globalUserManager.users {
			userMap[mxid] = true
		}
		globalUserManager.mu.RUnlock()
	}
	if globalDB != nil {
		if dbUsers, err := globalDB.GetAllUsers(); err == nil {
			for _, u := range dbUsers {
				userMap[u.MXID] = true
			}
		}
	}

	var userIDs []id.UserID
	for uid := range userMap {
		userIDs = append(userIDs, uid)
	}

	_, _ = cryptoHelper.Machine().FetchKeys(ctx, userIDs, true)

	for _, uid := range userIDs {
		devs, err := cryptoHelper.Machine().CryptoStore.GetDevices(ctx, uid)
		if err == nil && devs != nil {
			for _, dev := range devs {
				if dev.Trust != id.TrustStateVerified {
					dev.Trust = id.TrustStateVerified
					_ = cryptoHelper.Machine().CryptoStore.PutDevice(ctx, uid, dev)
					log.Printf("[E2EE Device Verified] Device %s of %s set to TRUSTED/VERIFIED", dev.DeviceID, uid)
				}
			}
		}
	}
}

func isRoomEncrypted(ctx context.Context, roomID id.RoomID) bool {
	if roomID == "" {
		return false
	}
	var stateEv map[string]interface{}
	err := as.BotIntent().StateEvent(ctx, roomID, event.StateEncryption, "", &stateEv)
	return err == nil && stateEv != nil && len(stateEv) > 0
}

func sendE2EEEvent(ctx context.Context, roomID id.RoomID, content event.MessageEventContent) {
	if AppConfig.Bridge.Encryption.Require {
		if _, err := sendRequiredEvent(ctx, roomID, event.EventMessage, content, 0); err != nil {
			log.Printf("[E2EE] Skipped send to %s: %v", roomID, err)
		}
		return
	}
	if roomID == "" {
		log.Printf("[E2EE Send ERROR] sendE2EEEvent called with empty roomID, dropping event")
		return
	}

	if cryptoHelper != nil && cryptoHelper.Machine() != nil && isRoomEncrypted(ctx, roomID) {
		// Get all joined members of the room to share Megolm session keys to all devices
		membersResp, errMem := as.BotIntent().JoinedMembers(ctx, roomID)
		memberIDs := []id.UserID{as.BotMXID()}
		if errMem == nil && membersResp != nil {
			for uid := range membersResp.Joined {
				memberIDs = append(memberIDs, uid)
			}
		} else {
			if u := findUserByRoomID(roomID); u != nil {
				memberIDs = append(memberIDs, u.MXID)
			}
		}

		AutoTrustDevices(ctx, memberIDs...)

		_, _ = cryptoHelper.Machine().FetchKeys(ctx, memberIDs, true)
		err := cryptoHelper.Machine().ShareGroupSession(ctx, roomID, memberIDs)
		if err != nil {
			log.Printf("[E2EE Key Share Warning] ShareGroupSession for room %s: %v", roomID, err)
		}

		encryptedContent, err := cryptoHelper.Machine().EncryptMegolmEvent(ctx, roomID, event.EventMessage, content)
		if err == nil && encryptedContent != nil {
			_, errSend := as.BotIntent().SendMessageEvent(ctx, roomID, event.EventEncrypted, encryptedContent)
			if errSend == nil {
				debugLog("[E2EE SUCCESS] Sent encrypted event (%s) to room %s", content.MsgType, roomID)
				return
			}
			log.Printf("[E2EE Send Event Error] Room %s: %v", roomID, errSend)
		} else {
			log.Printf("[E2EE Encrypt Error] EncryptMegolmEvent for room %s failed: %v", roomID, err)
		}
	}

	// Fallback to unencrypted if E2EE fails or room is unencrypted
	_, errFallback := as.BotIntent().SendMessageEvent(ctx, roomID, event.EventMessage, content)
	if errFallback != nil {
		log.Printf("[Send Event Error] SendMessageEvent for room %s failed: %v", roomID, errFallback)
	}
}

var htmlLinkRegex = regexp.MustCompile(`(?i)<a\s+[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)

func stripHTMLTags(s string) string {
	s = htmlLinkRegex.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlLinkRegex.FindStringSubmatch(m)
		if len(sub) == 3 {
			u := strings.TrimSpace(sub[1])
			txt := strings.TrimSpace(sub[2])
			if txt == "" || txt == u {
				return u
			}
			return fmt.Sprintf("%s (%s)", txt, u)
		}
		return m
	})
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = strings.ReplaceAll(s, "</p>", "\n")
	s = strings.ReplaceAll(s, "</div>", "\n")
	s = strings.ReplaceAll(s, "</li>", "\n")
	s = strings.ReplaceAll(s, "</ol>", "\n")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&quot;", "\"")

	var builder strings.Builder
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
		} else if r == '>' {
			inTag = false
		} else if !inTag {
			builder.WriteRune(r)
		}
	}
	res := builder.String()
	res = strings.ReplaceAll(res, "\n\n\n", "\n\n")
	return strings.TrimSpace(res)
}

func prepareFormattedHTML(msg string) string {
	res := strings.ReplaceAll(msg, "\r", "")
	res = strings.ReplaceAll(res, "\n", "<br/>")
	return res
}

func sendEncryptedNotice(ctx context.Context, roomID id.RoomID, msg string) {
	plainBody := stripHTMLTags(msg)
	formattedHTML := prepareFormattedHTML(msg)

	content := event.MessageEventContent{
		MsgType:       event.MsgNotice,
		Body:          plainBody,
		Format:        event.FormatHTML,
		FormattedBody: formattedHTML,
	}
	go sendE2EEEvent(context.Background(), roomID, content)
}

// sendEncryptedMessage sends an encrypted m.text message (triggers push notifications).
func sendEncryptedMessage(ctx context.Context, roomID id.RoomID, msg string) {
	plainBody := stripHTMLTags(msg)
	formattedHTML := prepareFormattedHTML(msg)

	content := event.MessageEventContent{
		MsgType:       event.MsgText,
		Body:          plainBody,
		Format:        event.FormatHTML,
		FormattedBody: formattedHTML,
	}
	go sendE2EEEvent(context.Background(), roomID, content)
}

func sendEncryptedImage(ctx context.Context, roomID id.RoomID, imageBytes []byte, caption string) {
	if len(imageBytes) == 0 {
		return
	}
	bot := as.BotIntent()

	// Encrypt the image payload for E2EE room
	encFile := attachment.NewEncryptedFile()
	cipherText := encFile.Encrypt(imageBytes)

	resp, err := bot.UploadBytes(ctx, cipherText, "image/png") // uploading the encrypted payload
	if err != nil {
		log.Printf("Upload image to Matrix media repo failed: %v", err)
		return
	}

	content := event.MessageEventContent{
		MsgType: event.MsgImage,
		Body:    caption,
		File: &event.EncryptedFileInfo{
			EncryptedFile: *encFile,
			URL:           resp.ContentURI.CUString(),
		},
		Info: &event.FileInfo{
			MimeType: "image/png",
			Size:     len(imageBytes),
		},
	}
	sendE2EEEvent(ctx, roomID, content)
}

// An appservice can restart without a local copy of its public signing keys.
// Only bootstrap a new identity after a successful query for the bot itself.
func canBootstrapCrossSigning(ctx context.Context, client *mautrix.Client) (bool, error) {
	uid := client.UserID
	keys, err := client.QueryKeys(ctx, &mautrix.ReqQueryKeys{
		DeviceKeys: mautrix.DeviceKeysRequest{uid: {}},
	})
	if err != nil {
		return false, err
	}
	if keys == nil || keys.DeviceKeys == nil || len(keys.Failures) != 0 {
		return false, fmt.Errorf("incomplete homeserver key query")
	}
	_, master := keys.MasterKeys[uid]
	_, self := keys.SelfSigningKeys[uid]
	_, user := keys.UserSigningKeys[uid]
	return !master && !self && !user, nil
}

func GenerateAndUploadCrossSigningKeys(ctx context.Context) error {
	crossSigningMu.Lock()
	defer crossSigningMu.Unlock()
	if cryptoHelper == nil || cryptoHelper.Machine() == nil {
		return fmt.Errorf("cryptoHelper machine is nil")
	}

	debugLog("[CrossSigning] Checking existing Cross-Signing keys for @maxbot...")

	machine := cryptoHelper.Machine()
	existingKeys, err := machine.CryptoStore.GetCrossSigningKeys(ctx, machine.Client.UserID)
	if err != nil {
		return err
	}
	if len(existingKeys) > 0 {
		_ = SignOwnDevice(ctx)
		return nil
	}
	bootstrap, err := canBootstrapCrossSigning(ctx, machine.Client)
	if err != nil || !bootstrap {
		return err
	}

	log.Printf("[CrossSigning] No existing cross-signing keys found, generating new ones...")
	xsk, err := machine.GenerateCrossSigningKeys()
	if err != nil {
		return err
	}

	err = machine.PublishCrossSigningKeys(ctx, xsk, nil)
	if err != nil {
		return err
	}
	debugLog("[CrossSigning SUCCESS] Master, Self-Signing, and User-Signing keys published!")

	_ = SignOwnDevice(ctx)
	return nil
}

func SignOwnDevice(ctx context.Context) error {
	if cryptoHelper == nil || cryptoHelper.Machine() == nil {
		return fmt.Errorf("cryptoHelper machine is nil")
	}

	botDeviceID := as.BotIntent().Client.DeviceID
	botUserID := as.BotIntent().Client.UserID

	device, err := cryptoHelper.Machine().CryptoStore.GetDevice(ctx, botUserID, botDeviceID)
	if err != nil || device == nil {
		return fmt.Errorf("bot device %s not found in store: %v", botDeviceID, err)
	}

	err = cryptoHelper.Machine().SignOwnDevice(ctx, device)
	if err != nil {
		return fmt.Errorf("failed to sign own device: %w", err)
	}

	debugLog("[CrossSigning Device Signed] Successfully self-signed bot device %s!", botDeviceID)
	return nil
}

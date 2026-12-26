package bridge

func (u *User) rememberServiceContact(uid int64, contact map[string]interface{}) bool {
	options, _ := contact["options"].([]interface{})
	for _, opt := range options {
		if opt == "BOT" || opt == "OFFICIAL" {
			if u != nil && AppConfig.Sync.AutoCreateDMsOnMessage {
				u.serviceContacts.Store(uid, true)
			}
			return true
		}
	}
	return false
}

// Only live MAX notifications reach this check. Positive IDs alone are not
// sufficient: MAX derives a dialog ID by XORing the two participant IDs.
func (u *User) isNewIncomingDM(cid int64, payload map[string]interface{}) bool {
	u.mu.RLock()
	viewer, authed := u.MaxViewerID, u.IsAuthed
	hidden, kind, last := u.PortalIgnored[cid], u.PortalChatTypes[cid], u.PortalLastMsgID[cid]
	u.mu.RUnlock()
	if !authed || viewer <= 0 || hidden || cid <= 0 || cid == viewer ||
		isMaxSystemBotChatIDForUser(u, cid) || (kind != "" && kind != "DIALOG") {
		return false
	}
	msg, _ := payload["message"].(map[string]interface{})
	sender, mid := parseMaxInt64(msg["sender"]), parseMaxInt64(msg["id"])
	if sender <= 0 || sender == viewer || sender == MaxSystemBotUserID || viewer^sender != cid || mid == 0 || mid == last {
		return false
	}
	if _, service := u.serviceContacts.Load(sender); service {
		return false
	}
	if nested := parseMaxInt64(msg["chatId"]); nested != 0 && nested != cid {
		return false
	}
	if peer, known := u.ChatToUserID.Load(cid); known && peer != sender {
		return false
	}
	if chat, ok := payload["chat"].(map[string]interface{}); ok {
		kind, _ := chat["type"].(string)
		options, _ := chat["options"].(map[string]interface{})
		parts, _ := chat["participants"].(map[string]interface{})
		if (kind != "" && kind != "DIALOG") || chat["hasBots"] == true || options["SERVICE_CHAT"] == true || len(parts) > 2 {
			return false
		}
	}
	if parseMaxString(payload["event"]) != "" || parseMaxString(msg["event"]) != "" {
		return false
	}
	switch parseMaxString(msg["status"]) {
	case "REMOVED", "DELETED", "EDITED":
		return false
	}
	sent := parseMaxInt64(msg["time"])
	if sent == 0 {
		sent = parseMaxInt64(msg["date"])
	}
	if parseMaxInt64(msg["updateTime"]) > sent {
		return false
	}
	return true
}

func (u *User) canOpenIncomingDM(cid int64, payload map[string]interface{}) bool {
	if !u.isNewIncomingDM(cid, payload) {
		return false
	}
	msg, _ := payload["message"].(map[string]interface{})
	text, _ := msg["text"].(string)
	hasContent := text != ""
	attaches, _ := msg["attaches"].([]interface{})
	for _, raw := range attaches {
		att, _ := raw.(map[string]interface{})
		switch att["_type"] {
		case "CONTROL", "CALL":
			return false
		case "PHOTO", "STICKER", "FILE", "VIDEO", "AUDIO", "VOICE", "LOCATION", "POLL":
			hasContent = true
		}
	}
	return hasContent
}

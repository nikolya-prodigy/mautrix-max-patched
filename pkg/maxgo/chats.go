package maxgo

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// CreateDialog creates a new 1-on-1 dialog with targetUserID (Opcode 64 CONTROL "new").
func (c *Client) CreateDialog(targetUserID int64) (int64, error) {
	return c.CreateDialogCID(targetUserID, 0)
}

// CreateDialogCID creates a new 1-on-1 dialog using a preallocated client message ID.
func (c *Client) CreateDialogCID(targetUserID int64, cid int64) (int64, error) {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return 0, fmt.Errorf("ensure ready before create dialog failed: %w", err)
	}

	if cid == 0 {
		cid = c.NextCID()
	}
	payload := map[string]interface{}{
		"message": map[string]interface{}{
			"cid": NewMaxID(cid),
			"attaches": []map[string]interface{}{
				{
					"_type":    "CONTROL",
					"event":    "new",
					"chatType": "DIALOG",
					"userIds":  []int64{targetUserID},
				},
			},
		},
		"notify": true,
	}
	log.Printf("[MAX CreateDialog] Creating 1-on-1 dialog with UserID=%d via Opcode 64 (CID=%d)...", targetUserID, cid)
	return cid, c.SendPacket(0, OpcodeSendMessage, payload)
}

// GetChats requests up to count chats (Opcode 32).
func (c *Client) GetChats(count int) error {
	return c.GetChatsWithIDs(count, nil)
}

// GetChatsWithIDs requests chats or contact profiles for specific IDs (Opcode 32).
func (c *Client) GetChatsWithIDs(count int, chatIDs []int64) error {
	if count <= 0 {
		count = 50
	}
	payload := GetChatsPayload{
		Count:      count,
		ContactIDs: chatIDs,
	}
	return c.SendPacket(0, OpcodeGetChats, payload)
}

// FocusChat focuses a chat (Opcode 49), registering the session for typing notifications (Opcode 129)
// and refreshing chat metadata including pinned messages.
func (c *Client) FocusChat(chatID int64) error {
	if !c.IsConnected() || chatID == 0 {
		return nil
	}
	payload := map[string]interface{}{
		"chatId":      NewMaxID(chatID),
		"forward":     0,
		"backward":    1,
		"getMessages": true,
	}
	return c.SendPacket(0, OpcodeGetChat, payload)
}

// SubscribeToChat is a no-op retained for backward compatibility.
func (c *Client) SubscribeToChat(chatID int64) error {
	return nil
}

// ResolveLink resolves metadata for a chat invite link (Opcode 89).
func (c *Client) ResolveLink(ctx context.Context, link string) (map[string]interface{}, error) {
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(link, "http") && !strings.HasPrefix(link, "join/") {
		link = "join/" + link
	}
	pkt, err := c.SendPacketWithResponse(ctx, 0, OpcodeResolveLink, map[string]interface{}{"link": link})
	if err != nil {
		return nil, err
	}
	if m, ok := pkt.Payload.(map[string]interface{}); ok {
		return m, nil
	}
	return nil, fmt.Errorf("unexpected payload format")
}

// JoinChatByLink joins a chat or channel using an invite link (Opcode 57).
func (c *Client) JoinChatByLink(ctx context.Context, link string) (map[string]interface{}, error) {
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(link, "http") && !strings.HasPrefix(link, "join/") {
		link = "join/" + link
	}
	pkt, err := c.SendPacketWithResponse(ctx, 0, OpcodeJoinChatByLink, map[string]interface{}{"link": link})
	if err != nil {
		return nil, err
	}
	if m, ok := pkt.Payload.(map[string]interface{}); ok {
		return m, nil
	}
	return nil, fmt.Errorf("unexpected payload format")
}

// LeaveChat leaves a group chat or channel (Opcode 58).
func (c *Client) LeaveChat(ctx context.Context, chatID int64) error {
	log.Printf("[MAX LeaveChat] Sending Opcode 58 for ChatID=%d", chatID)
	_, err := c.SendPacketWithResponse(ctx, 0, OpcodeLeaveChat, map[string]interface{}{
		"chatId": NewMaxID(chatID),
	})
	if err != nil {
		log.Printf("[MAX LeaveChat] Error for ChatID=%d: %v", chatID, err)
		return err
	}
	log.Printf("[MAX LeaveChat] Successfully left ChatID=%d", chatID)
	return nil
}

// DeleteChat permanently deletes a chat or dialog (Opcode 52).
func (c *Client) DeleteChat(ctx context.Context, chatID int64) error {
	log.Printf("[MAX DeleteChat] Sending Opcode 52 for ChatID=%d", chatID)
	_, err := c.SendPacketWithResponse(ctx, 0, OpcodeDeleteChat, map[string]interface{}{
		"chatId": NewMaxID(chatID),
	})
	if err != nil {
		log.Printf("[MAX DeleteChat] Error for ChatID=%d: %v", chatID, err)
		return err
	}
	log.Printf("[MAX DeleteChat] Successfully deleted ChatID=%d", chatID)
	return nil
}

// ClearChat clears message history in a chat (Opcode 54).
func (c *Client) ClearChat(ctx context.Context, chatID int64) error {
	log.Printf("[MAX ClearChat] Sending Opcode 54 for ChatID=%d", chatID)
	_, err := c.SendPacketWithResponse(ctx, 0, OpcodeClearChat, map[string]interface{}{
		"chatId": NewMaxID(chatID),
	})
	if err != nil {
		log.Printf("[MAX ClearChat] Error for ChatID=%d: %v", chatID, err)
		return err
	}
	log.Printf("[MAX ClearChat] Successfully cleared ChatID=%d", chatID)
	return nil
}

// AddChatMembers adds users to a group chat or channel (Opcode 77, operation "add").
func (c *Client) AddChatMembers(ctx context.Context, chatID int64, userIDs []int64) error {
	uids := make([]*MaxExtValue, len(userIDs))
	for i, id := range userIDs {
		uids[i] = NewMaxID(id)
	}
	payload := map[string]interface{}{
		"chatId":      NewMaxID(chatID),
		"userIds":     uids,
		"operation":   "add",
		"showHistory": true,
	}
	log.Printf("[MAX AddChatMembers] Adding %d users to ChatID=%d (Opcode %d)", len(userIDs), chatID, OpcodeChatAction)
	_, err := c.SendPacketWithResponse(ctx, 0, OpcodeChatAction, payload)
	if err != nil {
		log.Printf("[MAX AddChatMembers] Error for ChatID=%d: %v", chatID, err)
		return err
	}
	log.Printf("[MAX AddChatMembers] Successfully added users to ChatID=%d", chatID)
	return nil
}

// RemoveChatMember removes a user from a group chat or channel (Opcode 77, operation "remove").
func (c *Client) RemoveChatMember(ctx context.Context, chatID int64, userID int64) error {
	payload := map[string]interface{}{
		"chatId":    NewMaxID(chatID),
		"userIds":   []*MaxExtValue{NewMaxID(userID)},
		"operation": "remove",
	}
	log.Printf("[MAX RemoveChatMember] Removing UserID=%d from ChatID=%d (Opcode %d)", userID, chatID, OpcodeChatAction)
	_, err := c.SendPacketWithResponse(ctx, 0, OpcodeChatAction, payload)
	if err != nil {
		log.Printf("[MAX RemoveChatMember] Error for ChatID=%d: %v", chatID, err)
		return err
	}
	log.Printf("[MAX RemoveChatMember] Successfully removed UserID=%d from ChatID=%d", userID, chatID)
	return nil
}

// GetChat fetches detailed chat metadata (Opcode 49).
func (c *Client) GetChat(ctx context.Context, chatID int64) (map[string]interface{}, error) {
	payload := map[string]interface{}{
		"chatId":      NewMaxID(chatID),
		"forward":     0,
		"backward":    1,
		"getMessages": true,
	}
	pkt, err := c.SendPacketWithResponse(ctx, 0, OpcodeGetChat, payload)
	if err != nil {
		return nil, err
	}
	m, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected payload type: %T", pkt.Payload)
	}
	if chatRaw, ok := m["chat"].(map[string]interface{}); ok {
		return chatRaw, nil
	}
	return m, nil
}

// GetChatInviteLink returns the invite link for a chat (Opcode 49).
func (c *Client) GetChatInviteLink(ctx context.Context, chatID int64) (string, error) {
	chatRaw, err := c.GetChat(ctx, chatID)
	if err != nil {
		return "", err
	}
	link := parseExtString(chatRaw["link"])
	if link == "" {
		link = parseExtString(chatRaw["chatLink"])
	}
	if link == "" {
		if shortName := parseExtString(chatRaw["shortName"]); shortName != "" {
			link = "https://max.ru/" + strings.TrimPrefix(shortName, "@")
		}
	}
	return link, nil
}

// CreateChatOrChannel creates a new group chat or channel (Opcode 64 with a CONTROL attachment).
func (c *Client) CreateChatOrChannel(ctx context.Context, title string, chatType string, userIDs []int64) (*GlobalSearchChat, error) {
	if chatType == "" {
		chatType = "CHAT"
	}
	cid := time.Now().UnixNano()
	uids := make([]*MaxExtValue, len(userIDs))
	for i, id := range userIDs {
		uids[i] = NewMaxID(id)
	}

	attach := map[string]interface{}{
		"_type":    "CONTROL",
		"event":    "new",
		"chatType": chatType,
		"title":    title,
		"userIds":  uids,
	}

	payload := map[string]interface{}{
		"message": map[string]interface{}{
			"cid":      NewMaxID(cid),
			"attaches": []interface{}{attach},
		},
		"notify": true,
	}

	log.Printf("[MAX CreateChat] Creating %s title=%q with %d users (cid=%d)", chatType, title, len(userIDs), cid)
	pkt, err := c.SendPacketWithResponse(ctx, 0, OpcodeSendMessage, payload)
	if err != nil {
		return nil, fmt.Errorf("create %s failed: %w", chatType, err)
	}

	m, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected payload from create chat: %T", pkt.Payload)
	}
	chatRaw, ok := m["chat"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("no chat field in create response: %+v", m)
	}

	chatID := parseExtInt64(chatRaw["id"])
	if chatID == 0 {
		chatID = parseExtInt64(chatRaw["chatId"])
	}

	link := parseExtString(chatRaw["link"])
	if link == "" {
		link = parseExtString(chatRaw["chatLink"])
	}

	return &GlobalSearchChat{
		ID:          chatID,
		Title:       parseExtString(chatRaw["title"]),
		Type:        parseExtString(chatRaw["type"]),
		Description: parseExtString(chatRaw["description"]),
		Link:        link,
		Access:      parseExtString(chatRaw["access"]),
	}, nil
}

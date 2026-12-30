package maxgo

import (
	"context"
	"fmt"
	"log"
	"time"
)

// SendUploadNotification sends a chat activity indicator (such as "TEXT" or "PHOTO") via Opcode 65.
func (c *Client) SendUploadNotification(chatID int64, attachType string) error {
	payload := map[string]interface{}{
		"chatId": NewMaxID(chatID),
		"type":   attachType,
	}
	return c.SendPacket(0, OpcodeUploadTyping, payload)
}

// SendTypingNotification sends a typing indicator to chatID (Opcode 65).
func (c *Client) SendTypingNotification(chatID int64) error {
	return c.SendUploadNotification(chatID, "TEXT")
}

// SendMessage sends a plain text message to chatID (Opcode 64).
func (c *Client) SendMessage(chatID int64, text string) (int64, error) {
	return c.SendMessageWithAttaches(chatID, text, nil)
}

// SendMessageCID sends a plain text message using a preallocated client message ID.
func (c *Client) SendMessageCID(chatID int64, cid int64, text string) (int64, error) {
	return c.SendMessageWithAttachesCID(chatID, cid, text, nil)
}

// SendMessageWithAttaches sends a message with optional raw attachments.
func (c *Client) SendMessageWithAttaches(chatID int64, text string, attaches []map[string]interface{}) (int64, error) {
	return c.SendMessageWithAttachesCID(chatID, 0, text, attaches)
}

// SendMessageWithAttachesCID sends a message with attachments using a preallocated client message ID.
func (c *Client) SendMessageWithAttachesCID(chatID int64, cid int64, text string, attaches []map[string]interface{}) (int64, error) {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return 0, fmt.Errorf("ensure ready before send failed: %w", err)
	}

	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()

	// Saved Messages requires chatID == 0 in the MAX WebSocket protocol.
	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	if cid == 0 {
		cid = c.NextCID()
	}
	payload := SendMessagePayload{
		ChatID: chatID,
		Message: MessageBody{
			Text:     text,
			CID:      NewMaxID(cid),
			Attaches: attaches,
		},
	}
	return cid, c.sendOutbound(OpcodeSendMessage, payload)
}

// SendMessageWithReply sends a text message replying to replyToMaxMsgID (Opcode 64).
func (c *Client) SendMessageWithReply(chatID int64, text string, replyToMaxMsgID int64) (int64, error) {
	return c.SendMessageWithReplyCID(chatID, 0, text, replyToMaxMsgID)
}

// SendMessageWithReplyCID sends a reply message using a preallocated client message ID.
func (c *Client) SendMessageWithReplyCID(chatID int64, cid int64, text string, replyToMaxMsgID int64) (int64, error) {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return 0, fmt.Errorf("ensure ready before send failed: %w", err)
	}

	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()

	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	if cid == 0 {
		cid = c.NextCID()
	}
	payload := SendMessagePayload{ChatID: chatID, Message: MessageBody{
		Text: text, CID: NewMaxID(cid), Link: map[string]any{"messageId": NewMaxID(replyToMaxMsgID), "type": "REPLY"},
	}}
	return cid, c.sendOutbound(OpcodeSendMessage, payload)
}

// EditMessage edits an existing message in MAX (Opcode 67).
func (c *Client) EditMessage(chatID int64, maxMsgID int64, text string) (int64, error) {
	return c.EditMessageCID(chatID, 0, maxMsgID, text)
}

// EditMessageCID edits an existing message using a preallocated client message ID.
func (c *Client) EditMessageCID(chatID int64, cid int64, maxMsgID int64, text string) (int64, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("client offline")
	}
	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()
	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	if cid == 0 {
		cid = c.NextCID()
	}
	payload := map[string]interface{}{
		"chatId":    chatID,
		"messageId": NewMaxID(maxMsgID),
		"text":      text,
	}
	return cid, c.sendOutbound(OpcodeEditMessage, payload)
}

// GetMessages requests up to count historical messages preceding fromMsgID (Opcode 49).
func (c *Client) GetMessages(chatID int64, fromMsgID int64, count int) error {
	return c.GetMessagesEx(chatID, fromMsgID, 0, count)
}

// GetMessagesEx requests message history with explicit forward and backward counts (Opcode 49).
func (c *Client) GetMessagesEx(chatID int64, fromMsgID int64, forward, backward int) error {
	_, err := c.GetMessagesExSeq(chatID, fromMsgID, forward, backward)
	return err
}

func (c *Client) buildGetMessagesPayload(chatID int64, fromMsgID int64, forward, backward int) GetMessagesPayload {
	payload := GetMessagesPayload{
		ChatID:      NewMaxID(chatID),
		Forward:     forward,
		Backward:    backward,
		GetMessages: true,
	}
	if fromMsgID != 0 {
		payload.From = NewMaxID(fromMsgID)
	} else if backward > 0 {
		// Backward pagination requires an anchor timestamp; default to now in milliseconds.
		payload.From = NewMaxID(time.Now().UnixMilli())
	}
	return payload
}

// GetMessagesExSeq requests message history and returns the packet sequence number.
func (c *Client) GetMessagesExSeq(chatID int64, fromMsgID int64, forward, backward int) (int16, error) {
	payload := c.buildGetMessagesPayload(chatID, fromMsgID, forward, backward)
	return c.SendPacketGetSeq(0, OpcodeGetMessages, payload)
}

// GetMessagesSync synchronously fetches message history and exclusively captures the matching Seq response.
func (c *Client) GetMessagesSync(ctx context.Context, chatID int64, fromMsgID int64, forward, backward int) (*Packet, error) {
	payload := c.buildGetMessagesPayload(chatID, fromMsgID, forward, backward)
	return c.SendPacketExclusive(ctx, 0, OpcodeGetMessages, payload)
}

// ReadMessage sends a read receipt up to messageID in chatID (Opcode 50).
func (c *Client) ReadMessage(chatID int64, messageID int64) error {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("ensure ready before read message failed: %w", err)
	}

	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()

	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	payload := map[string]interface{}{
		"type":      "READ_MESSAGE",
		"chatId":    NewMaxID(chatID),
		"messageId": NewMaxID(messageID),
		"mark":      NewMaxID(time.Now().UnixMilli()),
	}
	log.Printf("[MAX ReadMessage] ChatID=%d MsgID=%d", chatID, messageID)
	return c.SendPacket(0, OpcodeReadMessage, payload)
}

// DeleteMessage deletes a message for all participants in chatID (Opcode 66).
func (c *Client) DeleteMessage(chatID int64, messageID int64) error {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("ensure ready before delete failed: %w", err)
	}

	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()

	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	payload := map[string]interface{}{
		"chatId":     NewMaxID(chatID),
		"messageId":  NewMaxID(messageID),
		"messageIds": []interface{}{NewMaxID(messageID)},
		"forMe":      false,
	}
	log.Printf("[MAX DeleteMessage] ChatID=%d MsgID=%d", chatID, messageID)
	return c.SendPacket(0, OpcodeDeleteMessage, payload)
}

// PinMessage pins or unpins a message in chatID (Opcode 55).
func (c *Client) PinMessage(chatID int64, messageID int64, notify bool) error {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("ensure ready before pin failed: %w", err)
	}

	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()

	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	payload := map[string]interface{}{
		"chatId":       NewMaxID(chatID),
		"notifyPin":    notify,
		"pinMessageId": NewMaxID(messageID),
	}
	log.Printf("[MAX PinMessage] ChatID=%d MsgID=%d notify=%v", chatID, messageID, notify)
	return c.SendPacket(0, OpcodePinMessage, payload)
}

// PollQueryItem identifies a poll and its containing message for polling updates.
type PollQueryItem struct {
	PollID    int64 `json:"pollId"`
	MessageID int64 `json:"messageId"`
}

// GetPollUpdates requests current vote totals for polls in chatID (Opcode 306).
func (c *Client) GetPollUpdates(chatID int64, polls []PollQueryItem) error {
	pollsSlice := make([]map[string]interface{}, 0, len(polls))
	for _, p := range polls {
		pollsSlice = append(pollsSlice, map[string]interface{}{
			"pollId":    NewMaxID(p.PollID),
			"messageId": NewMaxID(p.MessageID),
		})
	}
	payload := map[string]interface{}{
		"chatId": NewMaxID(chatID),
		"polls":  pollsSlice,
	}
	log.Printf("[MAX GetPollUpdates] Querying %d polls in ChatID=%d (Opcode %d)", len(polls), chatID, OpcodeGetPollUpdates)
	return c.SendPacket(0, OpcodeGetPollUpdates, payload)
}

// VotePoll casts or retracts votes in a poll (Opcode 304).
func (c *Client) VotePoll(chatID, messageID, pollID int64, answerIDs []int64) error {
	answersExt := make([]interface{}, 0, len(answerIDs))
	for _, a := range answerIDs {
		answersExt = append(answersExt, a)
	}
	payload := map[string]interface{}{
		"chatId":     NewMaxID(chatID),
		"messageId":  NewMaxID(messageID),
		"pollId":     NewMaxID(pollID),
		"answersIds": answersExt,
	}
	log.Printf("[MAX VotePoll] Voting in ChatID=%d, MsgID=%d, PollID=%d, Answers=%v", chatID, messageID, pollID, answerIDs)
	return c.SendPacket(0, OpcodeVotePoll, payload)
}

// ForwardMessages forwards one or more messages to chatID (Opcode 70).
func (c *Client) ForwardMessages(chatID int64, messageIDs []int64) error {
	readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
	err := c.EnsureReady(readyCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("ensure ready before forward failed: %w", err)
	}

	c.mu.Lock()
	vID := c.viewerID
	c.mu.Unlock()

	if (vID != 0 && chatID == vID) || chatID == 0 {
		chatID = 0
	}

	msgIDsExt := make([]interface{}, 0, len(messageIDs))
	for _, m := range messageIDs {
		msgIDsExt = append(msgIDsExt, NewMaxID(m))
	}

	payload := map[string]interface{}{
		"chatId":     NewMaxID(chatID),
		"messageIds": msgIDsExt,
	}
	log.Printf("[MAX ForwardMessage] Forwarding %d messages to ChatID=%d (Opcode %d)", len(messageIDs), chatID, OpcodeForwardMessage)
	return c.SendPacket(0, OpcodeForwardMessage, payload)
}

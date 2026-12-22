package maxgo

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// GetContacts synchronously requests contact profiles (Opcode 32), correlating the response by Seq.
// Uses non-exclusive SendPacketWithResponse so shared Opcode 32 handlers can also update caches and storage.
func (c *Client) GetContacts(ctx context.Context, contactIDs []int64) ([]map[string]interface{}, error) {
	return c.getContacts(ctx, contactIDs, false)
}

// LookupContacts returns profiles only to the caller, without triggering
// synchronization or provisioning in the general contact handlers.
func (c *Client) LookupContacts(ctx context.Context, contactIDs []int64) ([]map[string]interface{}, error) {
	return c.getContacts(ctx, contactIDs, true)
}

func (c *Client) getContacts(ctx context.Context, contactIDs []int64, exclusive bool) ([]map[string]interface{}, error) {
	if len(contactIDs) == 0 {
		return nil, nil
	}
	payload := GetChatsPayload{
		Count:      len(contactIDs),
		ContactIDs: contactIDs,
	}
	send := c.SendPacketWithResponse
	if exclusive {
		send = c.SendPacketExclusive
	}
	pkt, err := send(ctx, 0, OpcodeGetChats, payload)
	if err != nil {
		return nil, err
	}
	m, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected Opcode 32 response payload: %T", pkt.Payload)
	}
	rawContacts, _ := m["contacts"].([]interface{})
	res := make([]map[string]interface{}, 0, len(rawContacts))
	for _, rc := range rawContacts {
		if cm, ok := rc.(map[string]interface{}); ok {
			res = append(res, cm)
		}
	}
	return res, nil
}

// SearchByPhone searches for a user by phone number (Opcode 46).
func (c *Client) SearchByPhone(phone string) error {
	if !strings.HasPrefix(phone, "+") {
		phone = "+" + phone
	}
	payload := map[string]interface{}{
		"phone": phone,
	}
	log.Printf("[MAX SearchByPhone] Searching by phone (Opcode %d)", OpcodeSearchByPhone)
	return c.SendPacket(0, OpcodeSearchByPhone, payload)
}

func parseExtInt64(v interface{}) int64 {
	if v == nil {
		return 0
	}
	switch val := v.(type) {
	case int64:
		return val
	case int:
		return int64(val)
	case int32:
		return int64(val)
	case float64:
		return int64(val)
	case uint64:
		return int64(val)
	case string:
		var n int64
		fmt.Sscanf(val, "%d", &n)
		return n
	case *MaxExtValue:
		if val != nil {
			return val.Value
		}
	case MaxExtValue:
		return val.Value
	case map[string]interface{}:
		if innerVal, ok := val["Value"]; ok {
			return parseExtInt64(innerVal)
		}
	default:
		str := fmt.Sprintf("%v", v)
		var n int64
		fmt.Sscanf(str, "%d", &n)
		return n
	}
	return 0
}

func parseExtString(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// SearchGlobal performs a global search across public channels, chats, and contacts (Opcode 60).
func (c *Client) SearchGlobal(ctx context.Context, query string, count int) ([]GlobalSearchResultItem, error) {
	if count <= 0 {
		count = 40
	}
	payload := GlobalSearchPayload{
		Query: query,
		Count: count,
		Type:  "ALL",
	}
	log.Printf("[MAX SearchGlobal] Searching query=%q count=%d (Opcode %d)", query, count, OpcodeMsgSearchGlobal)
	pkt, err := c.SendPacketWithResponse(ctx, 0, OpcodeMsgSearchGlobal, payload)
	if err != nil {
		return nil, err
	}
	m, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected payload type: %T", pkt.Payload)
	}
	rawResults, ok := m["result"].([]interface{})
	if !ok {
		return nil, nil
	}
	var items []GlobalSearchResultItem
	for _, raw := range rawResults {
		itemMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		var item GlobalSearchResultItem
		if chatRaw, ok := itemMap["chat"].(map[string]interface{}); ok {
			cid := parseExtInt64(chatRaw["id"])
			if cid == 0 {
				cid = parseExtInt64(chatRaw["chatId"])
			}
			pCount := int(parseExtInt64(chatRaw["participantsCount"]))
			if pCount == 0 {
				pCount = int(parseExtInt64(chatRaw["count"]))
			}
			link := parseExtString(chatRaw["link"])
			if link == "" {
				link = parseExtString(chatRaw["chatLink"])
			}
			icon := parseExtString(chatRaw["baseIconUrl"])
			if icon == "" {
				icon = parseExtString(chatRaw["iconUrl"])
			}
			item.Chat = &GlobalSearchChat{
				ID:                cid,
				Title:             parseExtString(chatRaw["title"]),
				Type:              parseExtString(chatRaw["type"]),
				Description:       parseExtString(chatRaw["description"]),
				ParticipantsCount: pCount,
				Link:              link,
				BaseIconURL:       icon,
				Access:            parseExtString(chatRaw["access"]),
			}
		}
		if contactRaw, ok := itemMap["contact"].(map[string]interface{}); ok {
			item.Contact = contactRaw
		}
		if hlRaw, ok := itemMap["highlights"].(map[string]interface{}); ok {
			item.Highlights = hlRaw
		}
		items = append(items, item)
	}
	return items, nil
}

// GetChannelSuggestions fetches recommended channels (Opcode 300 with folderId "chat.channel.folder").
func (c *Client) GetChannelSuggestions(ctx context.Context) ([]GlobalSearchChat, error) {
	payload := FolderChatsSuggestionPayload{
		FolderID:    "chat.channel.folder",
		UserChatIDs: []int64{},
	}
	log.Printf("[MAX GetChannelSuggestions] Requesting suggestions for folder %q (Opcode %d)", payload.FolderID, OpcodeGetFolderChatsSuggestion)
	pkt, err := c.SendPacketWithResponse(ctx, 0, OpcodeGetFolderChatsSuggestion, payload)
	if err != nil {
		return nil, err
	}
	m, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected payload type: %T", pkt.Payload)
	}
	rawChats, ok := m["chats"].([]interface{})
	if !ok {
		if rawResults, okRes := m["result"].([]interface{}); okRes {
			rawChats = rawResults
		} else {
			return nil, nil
		}
	}
	var chats []GlobalSearchChat
	for _, raw := range rawChats {
		chatRaw, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		cid := parseExtInt64(chatRaw["id"])
		if cid == 0 {
			cid = parseExtInt64(chatRaw["chatId"])
		}
		pCount := int(parseExtInt64(chatRaw["participantsCount"]))
		if pCount == 0 {
			pCount = int(parseExtInt64(chatRaw["count"]))
		}
		link := parseExtString(chatRaw["link"])
		if link == "" {
			link = parseExtString(chatRaw["chatLink"])
		}
		icon := parseExtString(chatRaw["baseIconUrl"])
		if icon == "" {
			icon = parseExtString(chatRaw["iconUrl"])
		}
		cType := parseExtString(chatRaw["type"])
		if cType == "" {
			cType = "CHANNEL"
		}
		chats = append(chats, GlobalSearchChat{
			ID:                cid,
			Title:             parseExtString(chatRaw["title"]),
			Type:              cType,
			Description:       parseExtString(chatRaw["description"]),
			ParticipantsCount: pCount,
			Link:              link,
			BaseIconURL:       icon,
			Access:            parseExtString(chatRaw["access"]),
		})
	}
	return chats, nil
}

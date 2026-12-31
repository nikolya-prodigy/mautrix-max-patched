package bridge

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"sync"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

var userChatLocks sync.Map // "mxid:chatID" -> *sync.Mutex

func acquireKeyedMutex(m *sync.Map, key string) func() {
	muIface, _ := m.LoadOrStore(key, &sync.Mutex{})
	mu := muIface.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func lockUserChat(u *User, chatID int64) func() {
	if chatID == 0 {
		return func() {}
	}
	var mxid id.UserID
	if u != nil {
		mxid = u.MXID
	}
	return acquireKeyedMutex(&userChatLocks, fmt.Sprintf("%s:%d", mxid, chatID))
}

func extractPacketChatID(pkt *maxgo.Packet) int64 {
	if pkt == nil {
		return 0
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return 0
	}
	if cid := parseMaxInt64(payloadMap["chatId"]); cid != 0 {
		return cid
	}
	if chatMap, ok := payloadMap["chat"].(map[string]interface{}); ok && chatMap != nil {
		if cid := parseMaxInt64(chatMap["id"]); cid != 0 {
			return cid
		}
		if cid := parseMaxInt64(chatMap["cid"]); cid != 0 {
			return cid
		}
	}
	if msgMap, ok := payloadMap["message"].(map[string]interface{}); ok && msgMap != nil {
		if cid := parseMaxInt64(msgMap["chatId"]); cid != 0 {
			return cid
		}
	}
	if pkt.Opcode == 52 || pkt.Opcode == 58 {
		if cid := parseMaxInt64(payloadMap["id"]); cid != 0 {
			return cid
		}
	}
	return 0
}

// RouteUserPacket routes an incoming packet from a user's MAX WebSocket connection.
func RouteUserPacket(ctx context.Context, u *User, pkt *maxgo.Packet) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[PANIC RECOVERED in RouteUserPacket for %s] opcode=%d: %v\n%s", u.MXID, pkt.Opcode, r, debug.Stack())
		}
	}()

	if pkt.Cmd == 3 {
		handleServerError(ctx, u, pkt)
		return
	}

	dispatchOpcode(ctx, u, pkt)

	if isDebugMode && pkt.Opcode != 132 {
		debugLog("[MAX PACKET (%s)] Opcode=%d Cmd=%d Seq=%d",
			u.MXID, pkt.Opcode, pkt.Cmd, pkt.Seq)
	}
}

// dispatchOpcode dispatches a decoded packet to the corresponding opcode handler.
func dispatchOpcode(ctx context.Context, u *User, pkt *maxgo.Packet) {
	switch {
	case pkt.Opcode == maxgo.OpcodeRequestSMS:
		handleOpcodeSMSRequest(ctx, u, pkt)
	case pkt.Opcode == maxgo.OpcodeVerifySMS:
		handleOpcodeSMSVerify(ctx, u, pkt)
	case pkt.Opcode == maxgo.OpcodeAuth || pkt.Opcode == 224 || pkt.Opcode == maxgo.OpcodeLoginToken:
		handleOpcodeAuth(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeGetMessages || pkt.Opcode == 33 || pkt.Opcode == 49:
		handleOpcodeHistory(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeSendMessage || pkt.Opcode == 64:
		if cid := extractPacketChatID(pkt); cid != 0 {
			unlock := lockUserChat(u, cid)
			defer unlock()
		}
		handleOpcodeSendResponse(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeRecvMessage || pkt.Opcode == 128:
		if cid := extractPacketChatID(pkt); cid != 0 {
			unlock := lockUserChat(u, cid)
			defer unlock()
		}
		handleMaxMessage(ctx, u, pkt, pkt.Cmd == 0)

	case pkt.Opcode == 65 || pkt.Opcode == 129:
		if pkt.Cmd == 0 {
			handleOpcodeTyping(ctx, u, pkt)
		}

	case pkt.Opcode == 130:
		if cid := extractPacketChatID(pkt); cid != 0 {
			unlock := lockUserChat(u, cid)
			defer unlock()
		}
		handleOpcodeReadReceipt(ctx, u, pkt)

	case pkt.Opcode == 155 || pkt.Opcode == 156 || pkt.Opcode == 178:
		if cid := extractPacketChatID(pkt); cid != 0 {
			unlock := lockUserChat(u, cid)
			defer unlock()
		}
		handleOpcodeReaction(ctx, u, pkt)

	case pkt.Opcode == 46:
		handleOpcodeSearchResult(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeGetChats || pkt.Opcode == 32:
		handleOpcodeContacts(ctx, u, pkt)

	case pkt.Opcode == 132:
		handleOpcodePresence(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeNotifContactUpdate:
		handleOpcodeContactUpdate(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeNotifChatUpdate:
		if cid := extractPacketChatID(pkt); cid != 0 {
			unlock := lockUserChat(u, cid)
			defer unlock()
		}
		handleOpcodeChatUpdate(ctx, u, pkt)

	case pkt.Opcode == maxgo.OpcodeGetPollUpdates || pkt.Opcode == 306:
		handleOpcodePollUpdates(ctx, u, pkt)

	case pkt.Opcode == 52 || pkt.Opcode == 58:
		if cid := extractPacketChatID(pkt); cid != 0 {
			unlock := lockUserChat(u, cid)
			defer unlock()
		}
		handleOpcodeChatDeleteOrLeave(ctx, u, pkt)

	case pkt.Opcode == 165 && pkt.Cmd == 0 && u != nil:
		data, _ := pkt.Payload.(map[string]any)
		items, _ := data["callHistoryItems"].([]any)
		if u.callProbeEnabled() {
			callProbeLog.Printf("push=165 history=%t", len(items) > 0)
		}
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			u.endCallFromData(item)
		}
	case pkt.Opcode == maxgo.OpcodeNotifIncomingCall:
		handleOpcodeIncomingCall(ctx, u, pkt)
	}
}

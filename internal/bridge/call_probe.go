package bridge

import (
	"fmt"
	"log"
	"maps"
	"os"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
)

// A short, explicitly configured probe must work on warn-only deployments.
// Keep normal bridge logging unchanged. Only fixed labels and booleans go here.
var callProbeLog = log.New(os.Stderr, "[CallProbe] ", 0)

func (u *User) callProbeEnabled() bool {
	return AppConfig.MAX.RingProbeRoom == "" && u.probeOwnerActive()
}

func (u *User) ringProbeEnabled() bool {
	return AppConfig.MAX.RingProbeRoom != "" && AppConfig.MAX.ExperimentalCallDeclineFor == "" && u.probeOwnerActive()
}

func (u *User) probeOwnerActive() bool {
	return u != nil && u.MXID != "" && string(u.MXID) == AppConfig.MAX.CallProbeFor &&
		AppConfig.Sync.ManualPortals && AppConfig.Bridge.Encryption.Require &&
		time.Now().Before(AppConfig.MAX.CallProbeUntil)
}

// Never pass an opaque MAX value to the logger, including on parse errors.
func callProbeSummary(data map[string]any, parsed, actionable bool) string {
	raw, _ := data["vcp"].(string)
	shape, err := inspectVCP(raw)
	uuid, _ := data["conversationId"].(string)
	return fmt.Sprintf("push=137 parsed=%t has_chat=%t zero_chat=%t fresh=%t uuid=%t caller=%t audio=%t vcp=%t text=%t lz4_json=%t signaling=%t token=%t stun=%t turn=%t eligible=%t",
		parsed, data["chatId"] != nil, data["chatId"] != nil && parseMaxInt64(data["chatId"]) == 0, recentCallTime(data["time"]), maxgo.IsCallConversationID(uuid), parseMaxInt64(data["callerId"]) > 0,
		data["type"] == "AUDIO", data["vcp"] != nil, raw != "", err == nil, shape.signaling, shape.token, shape.stun, shape.turn, actionable)
}

func (u *User) probeIncomingCall(pkt *maxgo.Packet, c callNotice, parsed bool) {
	if !u.callProbeEnabled() || pkt == nil || pkt.Cmd != 0 || pkt.Opcode != maxgo.OpcodeNotifIncomingCall {
		return
	}
	data, ok := pkt.Payload.(map[string]any)
	if !ok || data["outgoing"] == true {
		return
	}
	if nested, ok := data["call"].(map[string]any); ok {
		data = maps.Clone(data)
		maps.Copy(data, nested)
	}
	if data["outgoing"] == true || isGroupChatType(parseMaxString(data["chatType"])) || isGroupChatType(parseMaxString(data["type"])) || parseMaxInt64(data["chatId"]) < 0 {
		return
	}
	u.mu.RLock()
	chat := parseMaxInt64(data["chatId"])
	if chat == 0 {
		chat = u.MaxViewerID ^ parseMaxInt64(data["callerId"])
	}
	allowed := u.IsAuthed && u.MaxViewerID > 0 && !u.PortalIgnored[chat] && !isGroupChatType(u.PortalChatTypes[chat])
	u.mu.RUnlock()
	if !allowed {
		callProbeLog.Print("push=137 filtered=true")
		return
	}
	callProbeLog.Print(callProbeSummary(data, parsed, c.conversation != ""))
}

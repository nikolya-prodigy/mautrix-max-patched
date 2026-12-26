package maxgo

import (
	"context"
	"errors"
	"time"
)

const OpcodeSendCallback = 118

var ErrCallbackRejected = errors.New("MAX rejected the button press")

// PressCallback sends one explicit action. Never log opaque callback data
// or retry on timeout: the bot may already have applied the action.
func (c *Client) PressCallback(ctx context.Context, callbackID, payload string) (map[string]any, error) {
	if callbackID == "" || !c.IsConnected() {
		return nil, errors.New("callback unavailable")
	}
	pkt, err := c.SendPacketExclusive(ctx, 0, OpcodeSendCallback, map[string]any{
		"callbackId": callbackID, "type": "CALLBACK", "payload": payload, "timestamp": time.Now().UnixMilli(),
	})
	if err != nil {
		return nil, err
	}
	data, _ := pkt.Payload.(map[string]any)
	if pkt.Opcode != OpcodeSendCallback || data["success"] != true {
		if data["success"] == false {
			return nil, ErrCallbackRejected
		}
		return nil, errors.New("missing callback confirmation")
	}
	return data, nil
}

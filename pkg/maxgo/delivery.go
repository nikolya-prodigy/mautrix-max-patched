package maxgo

import (
	"context"
	"errors"
	"time"
)

// ErrRejected is an explicit negative acknowledgement. Any other send error
// may have occurred after MAX accepted a write. Retrying could duplicate it.
var ErrRejected = errors.New("MAX rejected the request")
var ErrUnconfirmed = errors.New("missing or inconsistent MAX acknowledgement")

func (c *Client) sendOutbound(op int16, payload any) error {
	if !c.ConfirmSends {
		return c.SendPacket(0, op, payload)
	}
	ctx, cancel := context.WithTimeout(c.lifecycleContext(nil), 20*time.Second)
	defer cancel()
	return c.confirmOutbound(ctx, op, payload)
}

func (c *Client) confirmOutbound(ctx context.Context, op int16, payload any) error {
	// Readiness was already checked by the caller. Never start a second
	// connection or reissue the write if the transport changes.
	pkt, err := c.sendRawPacketWithResponse(ctx, nil, 0, op, payload, false)
	if err != nil {
		var refusal *serverError
		if errors.As(err, &refusal) {
			return ErrRejected
		}
		return ErrUnconfirmed
	}
	if pkt == nil || pkt.Cmd != 1 || pkt.Opcode != op {
		return ErrUnconfirmed
	}
	data, _ := pkt.Payload.(map[string]any)
	if code, _ := data["error"].(string); code != "" {
		return ErrRejected
	}
	if req, ok := payload.(SendMessagePayload); ok {
		msg, _ := data["message"].(map[string]any)
		if parseExtInt64(msg["id"]) == 0 || req.Message.CID == nil || parseExtInt64(msg["cid"]) != req.Message.CID.Value {
			return ErrUnconfirmed
		}
		if chat := data["chatId"]; chat != nil && req.ChatID != 0 && parseExtInt64(chat) != req.ChatID {
			return ErrUnconfirmed
		}
	}
	return nil
}

package maxgo

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestDeliveryConfirmedWrites(t *testing.T) {
	var writes atomic.Int32
	srv := newMockMaxWSServer(t, nil)
	srv.handler = func(conn *websocket.Conn, p *Packet) {
		if p.Opcode == OpcodeInit || p.Opcode == OpcodeLoginToken {
			_ = srv.sendPacket(conn, 1, p.Seq, p.Opcode, map[string]any{"ok": true})
			return
		}
		writes.Add(1)
		data, _ := p.Payload.(map[string]any)
		msg, _ := data["message"].(map[string]any)
		switch msg["text"] {
		case "timeout":
			return
		case "refuse":
			_ = srv.sendPacket(conn, 3, p.Seq, p.Opcode, map[string]any{"error": "forbidden", "message": "sensitive"})
			return
		case "wrong":
			msg["cid"] = NewMaxID(999)
		case "wrong-chat":
			data["chatId"] = NewMaxID(111)
		}
		if msg != nil {
			msg["id"] = NewMaxID(777)
		}
		_ = srv.sendPacket(conn, 1, p.Seq, p.Opcode, data)
	}
	c := NewClient(srv.wsURL, "")
	c.SetAuth("tok", 1)
	c.ConfirmSends = true
	if err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, tc := range []struct {
		text string
		want error
	}{{"hello", nil}, {"refuse", ErrRejected}, {"wrong", ErrUnconfirmed}, {"wrong-chat", ErrUnconfirmed}} {
		if _, err := c.SendMessageCID(43, 55, tc.text); err != tc.want {
			t.Fatal(tc.text, err)
		}
	}
	if _, err := c.SendMessageWithReplyCID(43, 56, "reply", 123); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EditMessageCID(43, 57, 123, "update"); err != nil {
		t.Fatal(err)
	}
	if err := c.SendReaction(43, 123, "👍"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	err := c.confirmOutbound(ctx, OpcodeSendMessage, SendMessagePayload{ChatID: 43, Message: MessageBody{Text: "timeout", CID: NewMaxID(58)}})
	if err != ErrUnconfirmed || writes.Load() != 8 {
		t.Fatal("unexpected repeat or confirmation", err, writes.Load())
	}
}

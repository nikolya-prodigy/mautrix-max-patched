package maxgo

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestButtonCallbackProtocol(t *testing.T) {
	var count atomic.Int32
	srv := newMockMaxWSServer(t, nil)
	srv.handler = func(conn *websocket.Conn, pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeInit, OpcodeLoginToken:
			_ = srv.sendPacket(conn, 1, pkt.Seq, pkt.Opcode, map[string]any{"ok": true})
		case 118:
			count.Add(1)
			data, _ := pkt.Payload.(map[string]any)
			if pkt.Cmd != 0 || len(data) != 4 || data["callbackId"] != "ID" || data["type"] != "CALLBACK" || data["payload"] != "SeCrEt" || data["timestamp"] == nil {
				t.Error("wrong callback wire format")
			}
			_ = srv.sendPacket(conn, 1, pkt.Seq, pkt.Opcode, map[string]any{"success": count.Load() == 1})
		}
	}
	c := NewClient(srv.wsURL, "")
	c.SetAuth("token", 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.PressCallback(ctx, "ID", "SeCrEt"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PressCallback(ctx, "ID", "SeCrEt"); !errors.Is(err, ErrCallbackRejected) {
		t.Fatal(err)
	}
	if count.Load() != 2 {
		t.Fatal("unexpected retry")
	}
}

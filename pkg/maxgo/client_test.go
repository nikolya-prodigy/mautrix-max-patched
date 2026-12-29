package maxgo

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type mockMaxWSServer struct {
	t        *testing.T
	upgrader websocket.Upgrader
	srv      *httptest.Server
	wsURL    string

	mu      sync.Mutex
	conns   []*websocket.Conn
	handler func(conn *websocket.Conn, pkt *Packet)
}

func newMockMaxWSServer(t *testing.T, handler func(conn *websocket.Conn, pkt *Packet)) *mockMaxWSServer {
	t.Helper()
	m := &mockMaxWSServer{
		t:        t,
		upgrader: websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }},
		handler:  handler,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := m.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conns = append(m.conns, conn)
		m.mu.Unlock()

		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			pkt, err := DecodePacket(data)
			if err != nil {
				continue
			}
			if m.handler != nil {
				m.handler(conn, pkt)
			}
		}
	}))
	m.wsURL = "ws" + strings.TrimPrefix(m.srv.URL, "http")
	t.Cleanup(func() {
		m.mu.Lock()
		for _, c := range m.conns {
			_ = c.Close()
		}
		m.mu.Unlock()
		m.srv.Close()
	})
	return m
}

func (m *mockMaxWSServer) sendPacket(conn *websocket.Conn, cmd uint8, seq int16, opcode int16, payload interface{}) error {
	raw, err := EncodePacket(cmd, seq, opcode, payload)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return conn.WriteMessage(websocket.BinaryMessage, raw)
}

func (m *mockMaxWSServer) connectionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.conns)
}

func (m *mockMaxWSServer) connAt(idx int) *websocket.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns[idx]
}

func TestClientConnectHandshakeAndAuthReady(t *testing.T) {
	t.Run("ConnectWithTokenWaitsForAuthACK", func(t *testing.T) {
		var logs strings.Builder
		original := log.Writer()
		log.SetOutput(&logs)
		defer func() {
			log.SetOutput(original)
			if strings.Contains(logs.String(), "secret-token") || strings.Contains(logs.String(), "private-profile-name") {
				t.Error("WebSocket logs exposed authentication or profile data")
			}
		}()

		srv := newMockMaxWSServer(t, nil)
		srv.handler = func(conn *websocket.Conn, pkt *Packet) {
			switch pkt.Opcode {
			case OpcodeInit:
				_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeInit, map[string]interface{}{"ok": true})
			case OpcodeLoginToken:
				time.Sleep(35 * time.Millisecond)
				_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeLoginToken, map[string]interface{}{
					"profile": map[string]interface{}{"id": NewMaxID(777), "name": "private-profile-name"},
				})
			}
		}

		c := NewClient(srv.wsURL, "")
		c.SetAuth("secret-token", 777)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := c.Connect(ctx); err != nil {
			t.Fatalf("Connect failed: %v", err)
		}
		defer c.Close()

		if !c.IsConnected() {
			t.Fatal("expected IsConnected() to be true immediately after Connect")
		}
		if !c.IsReady() {
			t.Fatal("expected IsReady() to be true immediately after Connect with token")
		}
	})

	t.Run("ConnectWithoutTokenThenSetAuthAndSendAuth", func(t *testing.T) {
		srv := newMockMaxWSServer(t, nil)
		srv.handler = func(conn *websocket.Conn, pkt *Packet) {
			switch pkt.Opcode {
			case OpcodeInit:
				_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeInit, map[string]interface{}{"ok": true})
			case OpcodeLoginToken:
				time.Sleep(25 * time.Millisecond)
				_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeLoginToken, map[string]interface{}{
					"profile": map[string]interface{}{"id": NewMaxID(888)},
				})
			}
		}

		c := NewClient(srv.wsURL, "")
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		if err := c.Connect(ctx); err != nil {
			t.Fatalf("Connect without token failed: %v", err)
		}
		defer c.Close()

		// EnsureReady must not block while the client is open for QR/SMS auth before a token is set.
		if err := c.EnsureReady(ctx); err != nil {
			t.Fatalf("EnsureReady before token should return nil, got: %v", err)
		}

		c.SetAuth("new-token", 888)
		// EnsureReady must also not block between SetAuth and SendAuth.
		if err := c.EnsureReady(ctx); err != nil {
			t.Fatalf("EnsureReady after SetAuth should return nil, got: %v", err)
		}

		if err := c.SendAuth("new-token"); err != nil {
			t.Fatalf("SendAuth failed: %v", err)
		}
		if !c.IsReady() {
			t.Fatal("expected IsReady() to be true after SendAuth")
		}
	})
}

func TestClientNextCIDMonotonicConcurrent(t *testing.T) {
	c := NewClient("", "")
	const workers = 50
	const perWorker = 100

	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[int64]bool, workers*perWorker)

	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			var prev int64
			local := make([]int64, 0, perWorker)
			for i := 0; i < perWorker; i++ {
				id := c.NextCID()
				if id <= prev {
					t.Errorf("NextCID not strictly monotonic within goroutine: prev=%d cur=%d", prev, id)
				}
				prev = id
				local = append(local, id)
			}
			mu.Lock()
			for _, id := range local {
				if seen[id] {
					t.Errorf("duplicate CID detected: %d", id)
				}
				seen[id] = true
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(seen) != workers*perWorker {
		t.Fatalf("expected %d unique CIDs, got %d", workers*perWorker, len(seen))
	}
}

func TestClientConcurrentMediaRPCsCorrelatedBySeq(t *testing.T) {
	type reqEntry struct {
		conn *websocket.Conn
		pkt  *Packet
	}
	var reqMu sync.Mutex
	var buffered []reqEntry

	srv := newMockMaxWSServer(t, nil)
	srv.handler = func(conn *websocket.Conn, pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeInit:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeInit, map[string]interface{}{"ok": true})
		case OpcodeLoginToken:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeLoginToken, map[string]interface{}{"ok": true})
		case OpcodeGetUploadURL, OpcodeGetFileDownloadURL, 83, OpcodeGetVideoUploadURL, OpcodeGetFileUploadURL:
			reqMu.Lock()
			buffered = append(buffered, reqEntry{conn: conn, pkt: pkt})
			if len(buffered) == 5 {
				// Reply in reverse order to verify strict Seq-based correlation.
				for i := len(buffered) - 1; i >= 0; i-- {
					entry := buffered[i]
					var payload interface{}
					switch entry.pkt.Opcode {
					case OpcodeGetUploadURL:
						payload = map[string]interface{}{"url": "https://cdn.example/photo-upload"}
					case OpcodeGetFileDownloadURL:
						payload = map[string]interface{}{"url": "https://cdn.example/file-download"}
					case 83:
						payload = map[string]interface{}{"MP4_720": "https://cdn.example/video-720.mp4"}
					case OpcodeGetVideoUploadURL:
						payload = map[string]interface{}{
							"info": []interface{}{
								map[string]interface{}{
									"url":     "https://cdn.example/video-upload",
									"token":   "vtok",
									"videoId": NewMaxID(9001),
								},
							},
						}
					case OpcodeGetFileUploadURL:
						payload = map[string]interface{}{
							"info": []interface{}{
								map[string]interface{}{
									"url":    "https://cdn.example/file-upload",
									"token":  "ftok",
									"fileId": NewMaxID(9002),
								},
							},
						}
					}
					_ = srv.sendPacket(entry.conn, 1, entry.pkt.Seq, entry.pkt.Opcode, payload)
				}
			}
			reqMu.Unlock()
		}
	}

	c := NewClient(srv.wsURL, "")
	c.SetAuth("tok", 10)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer c.Close()

	var leakedMu sync.Mutex
	var leaked []int16
	unreg := c.OnPacket(func(pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeGetUploadURL, OpcodeGetFileDownloadURL, 83, OpcodeGetVideoUploadURL, OpcodeGetFileUploadURL:
			leakedMu.Lock()
			leaked = append(leaked, pkt.Opcode)
			leakedMu.Unlock()
		}
	})
	defer unreg()

	var wg sync.WaitGroup
	wg.Add(5)

	go func() {
		defer wg.Done()
		u, err := c.RequestUploadURL(ctx, 123, 1)
		if err != nil || u != "https://cdn.example/photo-upload" {
			t.Errorf("RequestUploadURL mismatch: url=%q err=%v", u, err)
		}
	}()
	go func() {
		defer wg.Done()
		u, err := c.RequestFileDownloadURL(ctx, 55, 123, 77, "REGULAR", "tok")
		if err != nil || u != "https://cdn.example/file-download" {
			t.Errorf("RequestFileDownloadURL mismatch: url=%q err=%v", u, err)
		}
	}()
	go func() {
		defer wg.Done()
		u, err := c.RequestVideoDownloadURL(ctx, 66, 123, 78, "tok")
		if err != nil || u != "https://cdn.example/video-720.mp4" {
			t.Errorf("RequestVideoDownloadURL mismatch: url=%q err=%v", u, err)
		}
	}()
	go func() {
		defer wg.Done()
		vid, tok, u, err := c.RequestVideoUploadURL(ctx)
		if err != nil || vid != 9001 || tok != "vtok" || u != "https://cdn.example/video-upload" {
			t.Errorf("RequestVideoUploadURL mismatch: id=%d tok=%q url=%q err=%v", vid, tok, u, err)
		}
	}()
	go func() {
		defer wg.Done()
		fid, tok, u, err := c.RequestFileUploadURL(ctx)
		if err != nil || fid != 9002 || tok != "ftok" || u != "https://cdn.example/file-upload" {
			t.Errorf("RequestFileUploadURL mismatch: id=%d tok=%q url=%q err=%v", fid, tok, u, err)
		}
	}()

	wg.Wait()

	leakedMu.Lock()
	defer leakedMu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("expected zero leaked exclusive media RPC packets in OnPacket, got opcodes: %v", leaked)
	}
}

func TestClientWaitForFileReadyBufferedAndLive(t *testing.T) {
	srv := newMockMaxWSServer(t, nil)
	srv.handler = func(conn *websocket.Conn, pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeInit:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeInit, map[string]interface{}{"ok": true})
		case OpcodeLoginToken:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeLoginToken, map[string]interface{}{"ok": true})
			// Early Opcode 136 push before WaitForFileReady is called.
			_ = srv.sendPacket(conn, 0, 0, 136, map[string]interface{}{"fileId": NewMaxID(1001)})
		}
	}

	c := NewClient(srv.wsURL, "")
	c.SetAuth("tok", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer c.Close()

	// Wait for readLoop to process the early Opcode 136 push.
	deadline := time.Now().Add(1 * time.Second)
	for {
		c.readyFilesMu.Lock()
		_, ok := c.readyFiles[1001]
		c.readyFilesMu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for buffered Opcode 136")
		}
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	c.WaitForFileReady(ctx, 1001, 2*time.Second)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("expected buffered WaitForFileReady to return immediately, took %v", elapsed)
	}

	// Live Opcode 136 push.
	conn := srv.connAt(0)
	go func() {
		time.Sleep(25 * time.Millisecond)
		_ = srv.sendPacket(conn, 0, 0, 136, map[string]interface{}{"fileId": NewMaxID(1002)})
	}()
	startLive := time.Now()
	c.WaitForFileReady(ctx, 1002, 2*time.Second)
	if elapsed := time.Since(startLive); elapsed > 500*time.Millisecond {
		t.Fatalf("expected live WaitForFileReady to wake up on Opcode 136, took %v", elapsed)
	}

	// Waiter cleanup on context cancellation.
	canceledCtx, cancelWait := context.WithCancel(ctx)
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancelWait()
	}()
	c.WaitForFileReady(canceledCtx, 1003, 2*time.Second)

	c.readyFilesMu.Lock()
	remWaiters := len(c.readyWaiters[1003])
	c.readyFilesMu.Unlock()
	if remWaiters != 0 {
		t.Fatalf("expected 0 remaining waiters after cancel, got %d", remWaiters)
	}
}

func TestClientGetMessagesSyncExclusiveAndGetContactsShared(t *testing.T) {
	srv := newMockMaxWSServer(t, nil)
	srv.handler = func(conn *websocket.Conn, pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeInit:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeInit, map[string]interface{}{"ok": true})
		case OpcodeLoginToken:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeLoginToken, map[string]interface{}{"ok": true})
		case OpcodeGetMessages:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeGetMessages, map[string]interface{}{
				"chatId": NewMaxID(555),
				"messages": []interface{}{
					map[string]interface{}{"id": NewMaxID(1), "text": "hello"},
				},
			})
		case OpcodeGetChats:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeGetChats, map[string]interface{}{
				"contacts": []interface{}{
					map[string]interface{}{"id": NewMaxID(42), "firstName": "Ivan"},
				},
			})
		}
	}

	c := NewClient(srv.wsURL, "")
	c.SetAuth("tok", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer c.Close()

	var seenMu sync.Mutex
	seenOpcodes := make(map[int16]int)
	unreg := c.OnPacket(func(pkt *Packet) {
		seenMu.Lock()
		seenOpcodes[pkt.Opcode]++
		seenMu.Unlock()
	})
	defer unreg()

	histPkt, err := c.GetMessagesSync(ctx, 555, 0, 0, 10)
	if err != nil {
		t.Fatalf("GetMessagesSync failed: %v", err)
	}
	if histPkt == nil || histPkt.Opcode != OpcodeGetMessages {
		t.Fatalf("unexpected history packet: %+v", histPkt)
	}

	contacts, err := c.GetContacts(ctx, []int64{42})
	if err != nil {
		t.Fatalf("GetContacts failed: %v", err)
	}
	if len(contacts) != 1 {
		t.Fatalf("expected 1 contact, got %d", len(contacts))
	}

	time.Sleep(15 * time.Millisecond)

	seenMu.Lock()
	defer seenMu.Unlock()
	if seenOpcodes[OpcodeGetMessages] != 0 {
		t.Fatalf("expected GetMessagesSync response to be exclusive, OnPacket saw %d copies", seenOpcodes[OpcodeGetMessages])
	}
	if seenOpcodes[OpcodeGetChats] != 1 {
		t.Fatalf("expected GetContacts response to be shared with OnPacket, saw %d copies", seenOpcodes[OpcodeGetChats])
	}
}

func TestClientStaleReadLoopDoesNotClobberReconnect(t *testing.T) {
	srv := newMockMaxWSServer(t, nil)
	srv.handler = func(conn *websocket.Conn, pkt *Packet) {
		switch pkt.Opcode {
		case OpcodeInit:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeInit, map[string]interface{}{"ok": true})
		case OpcodeLoginToken:
			_ = srv.sendPacket(conn, 1, pkt.Seq, OpcodeLoginToken, map[string]interface{}{"ok": true})
		}
	}

	c := NewClient(srv.wsURL, "")
	c.SetAuth("tok", 1)
	disconnectCh := make(chan struct{}, 4)
	c.OnDisconnect = func() {
		disconnectCh <- struct{}{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer c.Close()

	if srv.connectionCount() != 1 {
		t.Fatalf("expected 1 server connection, got %d", srv.connectionCount())
	}
	firstConn := srv.connAt(0)

	if err := c.Reconnect(); err != nil {
		t.Fatalf("Reconnect failed: %v", err)
	}
	if !c.IsConnected() {
		t.Fatal("expected IsConnected() true after Reconnect")
	}

	// Force-close the old connection; the stale readLoop must not clobber the new connection.
	_ = firstConn.Close()
	time.Sleep(50 * time.Millisecond)

	if !c.IsConnected() {
		t.Fatal("stale readLoop exit clobbered IsConnected() on new connection")
	}
	if !c.IsReady() {
		t.Fatal("stale readLoop exit clobbered IsReady() on new connection")
	}
	select {
	case <-disconnectCh:
		t.Fatal("stale readLoop should not invoke OnDisconnect after Reconnect replaced c.conn")
	default:
	}
}

func TestBuildInitHandshakeDynamicDeviceIDAndAppVersion(t *testing.T) {
	c1 := NewClient("", "")
	c2 := NewClient("", "")
	c2.SetAppVersion("26.9.0")

	p1 := c1.buildInitHandshakePayload()
	p1Repeat := c1.buildInitHandshakePayload()
	p2 := c2.buildInitHandshakePayload()

	if p1.DeviceID == "" || len(p1.DeviceID) != 36 {
		t.Fatalf("expected valid UUID v4 DeviceID, got %q", p1.DeviceID)
	}
	if p1.DeviceID != p1Repeat.DeviceID {
		t.Fatalf("expected stable DeviceID across reconnects, got %q vs %q", p1.DeviceID, p1Repeat.DeviceID)
	}
	if p1.DeviceID == p2.DeviceID {
		t.Fatalf("expected distinct dynamic DeviceIDs for different clients, both got %q", p1.DeviceID)
	}
	if p1.UserAgent.AppVersion != DefaultAppVersion {
		t.Fatalf("expected default appVersion %q, got %q", DefaultAppVersion, p1.UserAgent.AppVersion)
	}
	if p2.UserAgent.AppVersion != "26.9.0" {
		t.Fatalf("expected custom appVersion 26.9.0, got %q", p2.UserAgent.AppVersion)
	}
}

func TestBridgeStartupRetriesBeforeHandshake(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		first := attempts == 1
		mu.Unlock()
		if first {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			p, err := DecodePacket(data)
			if err != nil {
				return
			}
			msg, err := EncodePacket(1, p.Seq, p.Opcode, map[string]any{"ok": true})
			if err != nil {
				return
			}
			if conn.WriteMessage(websocket.BinaryMessage, msg) != nil {
				return
			}
		}
	}))
	defer server.Close()
	client := NewClient("ws"+strings.TrimPrefix(server.URL, "http"), DefaultAppKey)
	defer client.Close()
	client.SetAuth("test-token", 123)
	connected := make(chan bool, 2)
	offline := make(chan struct{}, 2)
	client.OnDisconnect = func() { offline <- struct{}{} }
	client.OnConnect = func() { connected <- client.IsReady() }
	client.ConnectWithRetry(t.Context())
	if client.IsReady() || len(offline) != 1 {
		t.Fatal("failed dial looked ready or no offline signal")
	}
	select {
	case ready := <-connected:
		if !ready {
			t.Fatal("connection notified before login confirmation")
		}
	case <-time.After(9 * time.Second):
		t.Fatal("initial failure not retried")
	}
}

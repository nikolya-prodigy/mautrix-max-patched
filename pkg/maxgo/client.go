// Package maxgo implements a WebSocket client and binary protocol codec for the MAX messenger.
package maxgo

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type serverError struct {
	code, message string
}

func (e *serverError) Error() string { return "server error: " + e.message }

// Default connection and client metadata values for the MAX web protocol.
const (
	DefaultWSURL      = "wss://api.oneme.ru/websocket"
	DefaultOrigin     = "https://web.max.ru"
	DefaultAppKey     = "D9QQOhewNKDgudTuGUOjQpuapcJI6ZwXf8IavpN8uVM1"
	DefaultAppVersion = "26.7.15"
	DefaultUA         = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"
)

// PacketHandler processes decoded incoming MAX protocol packets.
type PacketHandler func(pkt *Packet)

// Client manages a persistent MAX WebSocket connection, authentication state, and request/response correlation.
type Client struct {
	wsURL      string
	appKey     string
	appVersion string
	conn       *websocket.Conn
	seq        int32
	// ConfirmSends waits for a MAX acknowledgement for message writes. Set before connecting.
	ConfirmSends     bool
	handlers         map[int]PacketHandler
	nextHandlerID    int
	exclusiveWaiters map[int16]chan *Packet
	mu               sync.Mutex
	reconnectMu      sync.Mutex
	isReconnecting   int32
	cancelFunc       context.CancelFunc
	isOnline         atomic.Bool
	authReady        chan struct{}
	connClosed       chan struct{}
	parentCtx        context.Context
	authToken        string // Saved token used on reconnect
	viewerID         int64  // User ID for the auth cookie
	maxDeviceID      string // Stable device UUID v4 persisted per user
	isClosed         bool
	readyFilesMu     sync.Mutex
	readyFiles       map[int64]time.Time
	readyWaiters     map[int64][]chan struct{}
	OnConnect        func()
	OnDisconnect     func()
}

// NewClient constructs a new Client with optional custom WebSocket URL and application key.
func NewClient(wsURL string, appKey string) *Client {
	if wsURL == "" {
		wsURL = DefaultWSURL
	}
	if appKey == "" {
		appKey = DefaultAppKey
	}
	return &Client{
		wsURL:            wsURL,
		appKey:           appKey,
		appVersion:       DefaultAppVersion,
		handlers:         make(map[int]PacketHandler),
		exclusiveWaiters: make(map[int16]chan *Packet),
		readyFiles:       make(map[int64]time.Time),
		readyWaiters:     make(map[int64][]chan struct{}),
	}
}

// IsConnected reports whether the WebSocket connection is active and not explicitly closed.
func (c *Client) IsConnected() bool {
	if !c.isOnline.Load() {
		return false
	}
	c.mu.Lock()
	connected := c.conn != nil && !c.isClosed
	c.mu.Unlock()
	return connected
}

// ConnectionDone closes when this transport is replaced or disconnected.
// It is nil when no connection is open.
func (c *Client) ConnectionDone() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connClosed
}

// IsReady reports whether the transport is connected and token authentication has completed (or no token is set).
func (c *Client) IsReady() bool {
	if !c.isOnline.Load() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || c.isClosed {
		return false
	}
	if c.authToken == "" {
		return true
	}
	if c.authReady == nil {
		return false
	}
	select {
	case <-c.authReady:
		return true
	default:
		return false
	}
}

// The bridge correlates echo events across all concurrent MAX clients.
var lastCID atomic.Int64

// NextCID returns a unique, monotonically increasing client message ID.
func (c *Client) NextCID() int64 {
	now := time.Now().UnixMilli()
	for {
		prev := lastCID.Load()
		next := now
		if next <= prev {
			next = prev + 1
		}
		if lastCID.CompareAndSwap(prev, next) {
			return next
		}
	}
}

func (c *Client) lifecycleContext(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	c.mu.Lock()
	pCtx := c.parentCtx
	c.mu.Unlock()
	if pCtx != nil {
		return pCtx
	}
	return context.Background()
}

func (c *Client) markAuthReady(readyCh chan struct{}) {
	if readyCh == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.authReady != readyCh {
		return
	}
	select {
	case <-readyCh:
	default:
		close(readyCh)
	}
}

func (c *Client) markCurrentAuthReady() {
	c.mu.Lock()
	readyCh := c.authReady
	if readyCh != nil {
		select {
		case <-readyCh:
		default:
			close(readyCh)
		}
	}
	c.mu.Unlock()
}

func (c *Client) closeConnClosedLocked(closedCh chan struct{}) {
	if closedCh == nil {
		return
	}
	select {
	case <-closedCh:
	default:
		close(closedCh)
	}
}

func (c *Client) markFileReady(fileID int64) {
	if fileID == 0 {
		return
	}
	now := time.Now()
	c.readyFilesMu.Lock()
	c.pruneReadyFilesLocked(now)
	c.readyFiles[fileID] = now
	waiters := c.readyWaiters[fileID]
	delete(c.readyWaiters, fileID)
	c.readyFilesMu.Unlock()

	for _, ch := range waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (c *Client) pruneReadyFilesLocked(now time.Time) {
	const ttl = 5 * time.Minute
	for id, ts := range c.readyFiles {
		if now.Sub(ts) > ttl {
			delete(c.readyFiles, id)
		}
	}
}

// SetAuth configures the session auth token and viewer ID used for cookies and reconnects.
func (c *Client) SetAuth(token string, viewerID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authToken = token
	c.viewerID = viewerID
}

// GetViewerID returns the viewer ID of the currently configured user.
func (c *Client) GetViewerID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.viewerID
}

// SetMaxDeviceID sets the stable MAX device UUID sent during handshake.
// Callers should supply the same UUID across restarts.
func (c *Client) SetMaxDeviceID(deviceID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxDeviceID = deviceID
}

// GetMaxDeviceID returns the configured MAX device UUID.
func (c *Client) GetMaxDeviceID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxDeviceID
}

// SetAppVersion overrides the MAX web client version reported in the handshake (Opcode 6).
func (c *Client) SetAppVersion(version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if version != "" {
		c.appVersion = version
	}
}

// GetAppVersion returns the MAX web client version reported in the handshake.
func (c *Client) GetAppVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.appVersion == "" {
		return DefaultAppVersion
	}
	return c.appVersion
}

// OnPacket registers a handler for incoming packets and returns an unregister function.
func (c *Client) OnPacket(handler PacketHandler) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextHandlerID
	c.nextHandlerID++
	c.handlers[id] = handler

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.handlers, id)
	}
}

// Connect opens the WebSocket connection, sends the initial handshake, and authenticates if a token is set.
func (c *Client) Connect(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.parentCtx = ctx
	c.isClosed = false
	c.mu.Unlock()
	return c.connectInternal(ctx)
}

// ConnectWithRetry is for long-running bridge clients. A failed initial dial
// has no read loop to schedule recovery. Never reopen an explicitly closed client.
func (c *Client) ConnectWithRetry(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.parentCtx = ctx
	c.mu.Unlock()
	c.retryAfterError(ctx, c.reconnectIfDisconnected(ctx))
}

func (c *Client) ReconnectWithRetry() error {
	err := c.Reconnect()
	c.retryAfterError(c.lifecycleContext(nil), err)
	return err
}

func (c *Client) retryAfterError(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil {
		c.mu.Lock()
		notify, closed := c.OnDisconnect, c.isClosed
		c.mu.Unlock()
		if !closed {
			if notify != nil {
				notify()
			}
			c.triggerAutoReconnect()
		}
	}
}

func (c *Client) connectInternal(ctx context.Context) error {
	ctx = c.lifecycleContext(ctx)

	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return fmt.Errorf("client is closed")
	}
	token := c.authToken
	viewerID := c.viewerID
	c.mu.Unlock()

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	headers := http.Header{}
	headers.Set("User-Agent", DefaultUA)
	headers.Set("Origin", DefaultOrigin)
	headers.Set("Pragma", "no-cache")
	headers.Set("Accept-Language", "ru-RU,ru;q=0.9,en-US;q=0.8,en;q=0.7")
	if token != "" && viewerID != 0 {
		authJSON := fmt.Sprintf(`{"token":"%s","viewerId":%d}`, token, viewerID)
		headers.Set("Cookie", "__oneme_auth="+url.QueryEscape(authJSON))
	}

	conn, _, err := dialer.DialContext(ctx, c.wsURL, headers)
	if err != nil {
		return fmt.Errorf("failed to connect to MAX WS: %w", err)
	}

	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		return nil
	})

	var readyCh chan struct{}
	closedCh := make(chan struct{})
	baseCtx := c.lifecycleContext(ctx)
	childCtx, cancel := context.WithCancel(baseCtx)

	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		cancel()
		_ = conn.Close()
		return fmt.Errorf("client is closed")
	}
	token = c.authToken
	if token != "" {
		readyCh = make(chan struct{})
	}
	oldCancel := c.cancelFunc
	oldConn := c.conn
	oldConnClosed := c.connClosed
	c.conn = conn
	c.connClosed = closedCh
	c.authReady = readyCh
	c.cancelFunc = cancel
	c.isOnline.Store(true)
	atomic.StoreInt32(&c.seq, 0)
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if oldConn != nil && oldConn != conn {
		_ = oldConn.Close()
	}
	if oldConnClosed != nil {
		c.mu.Lock()
		c.closeConnClosedLocked(oldConnClosed)
		c.mu.Unlock()
	}

	failConnect := func(cause error) error {
		cancel()
		_ = conn.Close()
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
			c.isOnline.Store(false)
			c.closeConnClosedLocked(closedCh)
		}
		if c.authReady == readyCh {
			c.authReady = nil
		}
		c.mu.Unlock()
		return cause
	}

	go c.readLoop(childCtx, conn, closedCh)
	go c.startPingLoop(childCtx, conn)

	initCtx, initCancel := context.WithTimeout(ctx, 10*time.Second)
	defer initCancel()
	if err := c.sendInitHandshakeSync(initCtx, conn); err != nil {
		return failConnect(fmt.Errorf("failed to send handshake: %w", err))
	}

	if token != "" {
		log.Println("[MAX WS] Auto-authenticating with saved token...")
		authCtx, authCancel := context.WithTimeout(ctx, 15*time.Second)
		defer authCancel()
		payload := LoginTokenPayload{
			Token:       token,
			Interactive: true,
			ChatsCount:  40,
		}
		if _, err := c.sendRawPacketWithResponse(authCtx, conn, 0, OpcodeLoginToken, payload, false); err != nil {
			return failConnect(fmt.Errorf("failed to authenticate with saved token: %w", err))
		}
		c.markAuthReady(readyCh)
	}

	return nil
}

// Reconnect forces a WebSocket reconnect and re-authenticates with the saved token.
func (c *Client) Reconnect() error {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	return c.reconnectLocked(c.lifecycleContext(nil), false)
}

func (c *Client) reconnectIfDisconnected(ctx context.Context) error {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	return c.reconnectLocked(ctx, true)
}

func (c *Client) reconnectLocked(ctx context.Context, skipIfConnected bool) error {
	if skipIfConnected && c.IsConnected() {
		return nil
	}

	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return fmt.Errorf("client is closed")
	}
	oldCancel := c.cancelFunc
	oldConn := c.conn
	oldConnClosed := c.connClosed
	c.conn = nil
	c.connClosed = nil
	c.authReady = nil
	c.isOnline.Store(false)
	c.closeConnClosedLocked(oldConnClosed)
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if oldConn != nil {
		_ = oldConn.Close()
	}

	log.Println("[MAX WS] Reconnecting to MAX WebSocket...")

	if err := c.connectInternal(c.lifecycleContext(ctx)); err != nil {
		return fmt.Errorf("reconnect failed: %w", err)
	}
	log.Println("[MAX WS] Reconnected successfully!")

	c.mu.Lock()
	var onConnect func()
	if !c.isClosed {
		onConnect = c.OnConnect
	}
	c.mu.Unlock()

	if onConnect != nil {
		go onConnect()
	}
	return nil
}

// EnsureConnected reconnects if the WebSocket connection is currently offline.
func (c *Client) EnsureConnected() error {
	return c.EnsureConnectedContext(c.lifecycleContext(nil))
}

// EnsureConnectedContext reconnects using ctx if the WebSocket connection is currently offline.
func (c *Client) EnsureConnectedContext(ctx context.Context) error {
	if c.IsConnected() {
		return nil
	}
	log.Println("[MAX WS] Connection lost or offline, triggering auto-reconnect...")
	return c.reconnectIfDisconnected(c.lifecycleContext(ctx))
}

// EnsureReady ensures the WebSocket is connected and token authentication has completed (when a token is set).
func (c *Client) EnsureReady(ctx context.Context) error {
	ctx = c.lifecycleContext(ctx)
	if !c.IsConnected() {
		log.Println("[MAX WS] Connection lost or offline, ensuring connection and auth...")
		if err := c.reconnectIfDisconnected(ctx); err != nil {
			return err
		}
	}

	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return fmt.Errorf("client is closed")
	}
	if !c.isOnline.Load() || c.conn == nil {
		c.mu.Unlock()
		return fmt.Errorf("websocket is not connected")
	}
	hasToken := c.authToken != ""
	readyCh := c.authReady
	connClosed := c.connClosed
	c.mu.Unlock()

	if !hasToken || readyCh == nil {
		return nil
	}

	select {
	case <-readyCh:
		return nil
	case <-connClosed:
		return fmt.Errorf("websocket disconnected before auth completed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SendPacket encodes and sends a protocol packet without waiting for a response.
func (c *Client) SendPacket(cmd uint8, opcode int16, payload interface{}) error {
	_, err := c.SendPacketGetSeq(cmd, opcode, payload)
	return err
}

func isPreAuthOpcode(opcode int16) bool {
	switch opcode {
	case OpcodePing, OpcodeInit, OpcodeLoginToken, OpcodeSessionAuth,
		OpcodeAuth, OpcodeRequestSMS, OpcodeVerifySMS,
		OpcodeQRAuthRequest, OpcodeQRAuthPoll, OpcodeMobileLogin:
		return true
	default:
		return false
	}
}

// SendPacketGetSeq encodes and sends a protocol packet and returns its assigned sequence number.
func (c *Client) SendPacketGetSeq(cmd uint8, opcode int16, payload interface{}) (int16, error) {
	// Avoid re-entering reconnect during InitHandshake, Login, or ping replies.
	if !c.IsConnected() && opcode != OpcodeInit && cmd == 0 {
		if err := c.EnsureConnected(); err != nil {
			return 0, fmt.Errorf("websocket auto-reconnect failed: %w", err)
		}
	}
	if cmd == 0 && !isPreAuthOpcode(opcode) && !c.IsReady() {
		readyCtx, cancel := context.WithTimeout(c.lifecycleContext(nil), 15*time.Second)
		err := c.EnsureReady(readyCtx)
		cancel()
		if err != nil {
			return 0, fmt.Errorf("websocket auth readiness failed: %w", err)
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil || !c.isOnline.Load() || c.isClosed {
		return 0, fmt.Errorf("websocket is not connected")
	}

	seq := int16(atomic.AddInt32(&c.seq, 1))
	data, err := EncodePacket(cmd, seq, opcode, payload)
	if err != nil {
		return 0, fmt.Errorf("failed to encode packet: %w", err)
	}

	if err := c.conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		c.isOnline.Store(false)
		return 0, fmt.Errorf("failed to write WS binary message: %w", err)
	}

	log.Printf("[MAX WS SEND] Cmd=%d Seq=%d Opcode=%d", cmd, seq, opcode)
	return seq, nil
}

// SendPacketWithResponse sends a request and waits for the matching Seq response without suppressing PacketHandlers.
func (c *Client) SendPacketWithResponse(ctx context.Context, cmd uint8, opcode int16, payload interface{}) (*Packet, error) {
	ctx = c.lifecycleContext(ctx)
	if err := c.EnsureReady(ctx); err != nil {
		return nil, fmt.Errorf("websocket auto-reconnect failed: %w", err)
	}
	return c.sendRawPacketWithResponse(ctx, nil, cmd, opcode, payload, false)
}

// SendPacketExclusive sends a request and exclusively intercepts the matching Cmd=1/Cmd=3 response before PacketHandlers.
func (c *Client) SendPacketExclusive(ctx context.Context, cmd uint8, opcode int16, payload interface{}) (*Packet, error) {
	ctx = c.lifecycleContext(ctx)
	if err := c.EnsureReady(ctx); err != nil {
		return nil, fmt.Errorf("websocket auto-reconnect failed: %w", err)
	}
	return c.sendRawPacketWithResponse(ctx, nil, cmd, opcode, payload, true)
}

func (c *Client) sendRawPacketWithResponse(ctx context.Context, expectedConn *websocket.Conn, cmd uint8, opcode int16, payload interface{}, exclusive bool) (*Packet, error) {
	ctx = c.lifecycleContext(ctx)
	respCh := make(chan *Packet, 1)

	c.mu.Lock()
	targetConn := expectedConn
	if targetConn == nil {
		targetConn = c.conn
	}
	if targetConn == nil || c.conn != targetConn || !c.isOnline.Load() || c.isClosed {
		c.mu.Unlock()
		return nil, fmt.Errorf("websocket is not connected")
	}
	connClosed := c.connClosed

	seq := int16(atomic.AddInt32(&c.seq, 1))
	handlerID := -1
	if exclusive {
		if c.exclusiveWaiters == nil {
			c.exclusiveWaiters = make(map[int16]chan *Packet)
		}
		c.exclusiveWaiters[seq] = respCh
	} else {
		handlerID = c.nextHandlerID
		c.nextHandlerID++
		c.handlers[handlerID] = func(pkt *Packet) {
			if pkt.Seq == seq && (pkt.Cmd == 1 || pkt.Cmd == 3) {
				select {
				case respCh <- pkt:
				default:
				}
			}
		}
	}

	cleanupWaiterLocked := func() {
		if exclusive {
			if cur, ok := c.exclusiveWaiters[seq]; ok && cur == respCh {
				delete(c.exclusiveWaiters, seq)
			}
		} else if handlerID >= 0 {
			delete(c.handlers, handlerID)
		}
	}

	data, err := EncodePacket(cmd, seq, opcode, payload)
	if err != nil {
		cleanupWaiterLocked()
		c.mu.Unlock()
		return nil, fmt.Errorf("failed to encode packet: %w", err)
	}

	if err := targetConn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		cleanupWaiterLocked()
		if c.conn == targetConn {
			c.isOnline.Store(false)
		}
		c.mu.Unlock()
		return nil, fmt.Errorf("failed to write WS binary message: %w", err)
	}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		cleanupWaiterLocked()
		c.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-connClosed:
		return nil, fmt.Errorf("websocket closed before response")
	case pkt := <-respCh:
		if pkt.Cmd == 3 {
			if opcode == OpcodeLoginToken || opcode == OpcodeAuth || opcode == OpcodeSessionAuth {
				return nil, fmt.Errorf("MAX refused authentication (opcode %d)", opcode)
			}
			if m, ok := pkt.Payload.(map[string]interface{}); ok {
				msg, _ := m["localizedMessage"].(string)
				if msg == "" {
					msg, _ = m["message"].(string)
				}
				if msg == "" {
					msg, _ = m["error"].(string)
				}
				code, _ := m["error"].(string)
				return nil, &serverError{code: code, message: msg}
			}
			return nil, fmt.Errorf("server returned error (Cmd=3)")
		}
		return pkt, nil
	}
}

func (c *Client) startPingLoop(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.mu.Lock()
			active := c.conn == conn && c.isOnline.Load() && !c.isClosed
			c.mu.Unlock()
			if !active {
				return
			}
			_ = conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(5*time.Second))
			if err := c.SendPacket(1, 1, nil); err != nil {
				log.Printf("[MAX WS Ping Warning] Ping send failed: %v", err)
			}
		}
	}
}

func (c *Client) triggerAutoReconnect() {
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	if !atomic.CompareAndSwapInt32(&c.isReconnecting, 0, 1) {
		return
	}

	go func() {
		defer atomic.StoreInt32(&c.isReconnecting, 0)

		ctx := c.lifecycleContext(nil)

		for {
			select {
			case <-ctx.Done():
				log.Println("[MAX WS Auto-Reconnect] Parent context cancelled, stopping auto-reconnect.")
				return
			case <-time.After(5 * time.Second):
				c.mu.Lock()
				if c.isClosed {
					c.mu.Unlock()
					log.Println("[MAX WS Auto-Reconnect] Client is closed, stopping auto-reconnect loop.")
					return
				}
				online := c.isOnline.Load() && c.conn != nil
				c.mu.Unlock()
				if online {
					log.Println("[MAX WS Auto-Reconnect] Already connected, exiting reconnect loop.")
					return
				}

				log.Println("[MAX WS Auto-Reconnect] Attempting automatic WebSocket reconnection...")
				if err := c.reconnectIfDisconnected(ctx); err == nil {
					log.Println("[MAX WS Auto-Reconnect] Reconnection successful!")
					return
				} else {
					log.Printf("[MAX WS Auto-Reconnect Warning] Reconnection failed (%T), retrying in 5s", err)
				}
			}
		}
	}()
}

func (c *Client) readLoop(ctx context.Context, conn *websocket.Conn, closedCh chan struct{}) {
	defer func() {
		_ = conn.Close()

		c.mu.Lock()
		isCurrentConn := c.conn == conn
		if isCurrentConn {
			c.isOnline.Store(false)
			c.conn = nil
			c.closeConnClosedLocked(closedCh)
		}
		closed := c.isClosed
		onDisconnect := c.OnDisconnect
		pCtx := c.parentCtx
		c.mu.Unlock()
		log.Println("[MAX WS] readLoop exited, connection closed")

		if !isCurrentConn {
			return
		}

		if closed {
			log.Println("[MAX WS] Client explicitly closed, skipping OnDisconnect and auto-reconnect.")
			return
		}

		if onDisconnect != nil {
			go onDisconnect()
		}

		if pCtx == nil || pCtx.Err() == nil {
			c.triggerAutoReconnect()
		}
	}()

	_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))

	for {
		select {
		case <-ctx.Done():
			return
		default:
			_, data, err := conn.ReadMessage()
			if err != nil {
				log.Printf("[MAX WS] ReadMessage error: %v", err)
				return
			}

			_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))

			pkt, err := DecodePacket(data)
			if err != nil {
				log.Printf("[MAX WS RECV RAW ERROR] Failed to decode packet: %v", err)
				continue
			}

			log.Printf("[MAX WS RECV] Cmd=%d Seq=%d Opcode=%d Flags=%d", pkt.Cmd, pkt.Seq, pkt.Opcode, pkt.Flags)

			// Reply to server ping requests (Opcode 1).
			if pkt.Cmd == 0 && pkt.Opcode == 1 {
				_ = c.SendPacket(1, 1, nil)
				continue
			}

			// Mark token auth ready even when triggered manually via SendAuth.
			if pkt.Cmd == 1 && pkt.Opcode == OpcodeLoginToken {
				c.markCurrentAuthReady()
			}

			// Buffer file/video readiness pushes (Opcode 136) so WaitForFileReady handles early arrivals.
			if pkt.Opcode == 136 {
				if payloadMap, ok := pkt.Payload.(map[string]interface{}); ok {
					fID := parseExtInt64(payloadMap["audioId"])
					if fID == 0 {
						fID = parseExtInt64(payloadMap["fileId"])
					}
					if fID == 0 {
						fID = parseExtInt64(payloadMap["videoId"])
					}
					if fID > 0 {
						c.markFileReady(fID)
					}
				}
			}

			// Deliver to an exclusive Seq waiter before dispatching to shared handlers.
			if pkt.Cmd == 1 || pkt.Cmd == 3 {
				c.mu.Lock()
				exCh, hasExclusive := c.exclusiveWaiters[pkt.Seq]
				if hasExclusive {
					delete(c.exclusiveWaiters, pkt.Seq)
				}
				c.mu.Unlock()
				if hasExclusive {
					select {
					case exCh <- pkt:
					default:
					}
					continue
				}
			}

			c.mu.Lock()
			handlers := make([]PacketHandler, 0, len(c.handlers))
			for _, h := range c.handlers {
				handlers = append(handlers, h)
			}
			c.mu.Unlock()

			for _, h := range handlers {
				h(pkt)
			}
		}
	}
}

// Close shuts down the WebSocket connection and disables automatic reconnection.
func (c *Client) Close() error {
	c.mu.Lock()
	c.isClosed = true
	c.OnDisconnect = nil
	cancel := c.cancelFunc
	c.cancelFunc = nil
	conn := c.conn
	c.conn = nil
	closedCh := c.connClosed
	c.connClosed = nil
	c.isOnline.Store(false)
	c.closeConnClosedLocked(closedCh)
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}

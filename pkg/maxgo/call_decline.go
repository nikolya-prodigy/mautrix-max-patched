package maxgo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const callsEndpoint = "https://calls.okcdn.ru/fb.do"

var conversationUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func IsCallConversationID(s string) bool {
	return conversationUUID.MatchString(s) && s != "00000000-0000-0000-0000-000000000000"
}

var errCallUnavailable = errors.New("call session unavailable")
var errCallUnconfirmed = errors.New("call action unconfirmed")

// PrepareCallDecline binds the action to the original socket. Preparing the
// action sends nothing. Declining does not join the call or negotiate media.
func (c *Client) PrepareCallDecline(viewer int64, conversation string) func(context.Context) error {
	return c.prepareCallDecline(viewer, conversation, http.DefaultTransport)
}

func (c *Client) prepareCallDecline(viewer int64, conversation string, transport http.RoundTripper) func(context.Context) error {
	return c.prepareCallAction(viewer, conversation, transport, nil)
}

// PrepareAudioProbe binds a single explicit operator test to this login.
// Only the calls UID reaches the worker, never the login or session key.
// Return true only if this worker accepted the call and needs to hang up.
func (c *Client) PrepareAudioProbe(viewer int64, conversation string, run func(context.Context, string) bool) func(context.Context) error {
	if run == nil {
		return nil
	}
	return c.prepareCallAction(viewer, conversation, http.DefaultTransport, run)
}

func (c *Client) prepareCallAction(viewer int64, conversation string, transport http.RoundTripper, run func(context.Context, string) bool) func(context.Context) error {
	c.mu.Lock()
	conn, closed, current := c.conn, c.connClosed, c.viewerID
	c.mu.Unlock()
	if conn == nil || closed == nil || current != viewer || viewer <= 0 || !IsCallConversationID(conversation) || !c.IsConnected() {
		return nil
	}
	return func(ctx context.Context) error {
		if ctx.Err() != nil || c.GetViewerID() != viewer {
			return errCallUnavailable
		}
		timeout := 7 * time.Second
		if run != nil {
			timeout = 38 * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		go func() {
			select {
			case <-closed:
				cancel()
			case <-ctx.Done():
			}
		}()

		pkt, err := c.sendRawPacketWithResponse(ctx, conn, 0, OpcodeCallToken, map[string]any{}, true)
		if err != nil || pkt == nil || pkt.Cmd != 1 || pkt.Opcode != OpcodeCallToken {
			return errCallUnavailable
		}
		data, _ := pkt.Payload.(map[string]any)
		token, _ := data["token"].(string)
		if token == "" || c.GetViewerID() != viewer {
			return errCallUnavailable
		}

		// The MAX login token and the notification's signaling credentials are
		// never passed to the calls API. Both call secrets live for this action only.
		client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		session, err := json.Marshal(map[string]any{
			"auth_token": token, "client_type": "SDK_JS", "client_version": "1.1",
			"device_id": generateRandomUUIDv4(), "version": 3,
		})
		if err != nil {
			return errCallUnavailable
		}
		login, err := callForm(ctx, client, "auth.anonymLogin", url.Values{"session_data": {string(session)}})
		key, _ := login["session_key"].(string)
		if err != nil || key == "" || ctx.Err() != nil {
			return errCallUnavailable
		}
		c.mu.Lock()
		same := c.conn == conn && !c.isClosed && c.viewerID == viewer
		c.mu.Unlock()
		if !same {
			return errCallUnavailable
		}
		reason := "REJECTED"
		if run != nil {
			uid, _ := login["uid"].(string)
			if n, err := strconv.ParseInt(uid, 10, 64); err != nil || n <= 0 {
				return errCallUnavailable
			}
			if ext, ok := login["external_user_id"].(string); ok && ext != "" && ext != strconv.FormatInt(viewer, 10) {
				return errCallUnavailable
			}
			if !run(ctx, uid) {
				return errCallUnconfirmed
			}
			if ctx.Err() != nil || c.GetViewerID() != viewer {
				return errCallUnavailable
			}
			reason = "HUNGUP"
		}
		result, err := callForm(ctx, client, "vchat.hangupConversation", url.Values{
			"conversationId": {conversation}, "session_key": {key}, "reason": {reason},
		})
		if err != nil || len(result) != 0 {
			return errCallUnconfirmed
		}
		return nil
	}
}

// Keep credentials in the POST body. Never propagate response text or raw errors.
func callForm(ctx context.Context, client *http.Client, method string, form url.Values) (map[string]any, error) {
	form.Set("method", method)
	form.Set("format", "JSON")
	form.Set("application_key", "CNHIJPLGDIHBABABA") // public MAX web application identifier
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, callsEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errCallUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", DefaultUA)
	resp, err := client.Do(req)
	if err != nil {
		return nil, errCallUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errCallUnavailable
	}
	const limit = 64 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var result map[string]any
	if err != nil || len(b) > limit || json.Unmarshal(b, &result) != nil || result == nil ||
		result["error_code"] != nil || result["error"] != nil {
		return nil, errCallUnavailable
	}
	return result, nil
}

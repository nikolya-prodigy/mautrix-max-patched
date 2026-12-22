package bridge

import (
	"context"
	"log"
	"strings"
	"unicode"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
)

type commandContext struct {
	ctx      context.Context
	u        *User
	client   *maxgo.Client
	evt      *event.Event
	cmdClean string
}

type commandGroup struct {
	name    string
	handler func(c *commandContext) bool
}

var controlCommandGroups = []commandGroup{
	{name: "auth", handler: handleAuthCommands},
	{name: "admin", handler: handleAdminCommands},
	{name: "portals", handler: handlePortalCommands},
}

// Fold the verb only. Passwords, invite links and names are case-sensitive.
func normalizeCommand(body string) string {
	cmd := strings.TrimSpace(body)
	cmd = strings.TrimPrefix(cmd, "!")
	cmd = strings.TrimSpace(strings.TrimPrefix(cmd, "/"))
	if i := strings.IndexFunc(cmd, unicode.IsSpace); i >= 0 {
		return strings.ToLower(cmd[:i]) + " " + strings.TrimSpace(cmd[i:])
	}
	return strings.ToLower(cmd)
}

// handleControlRoomCommands dispatches bot commands sent in the control DM or prefixed portal commands.
func handleControlRoomCommands(ctx context.Context, u *User, evt *event.Event, body string) bool {
	if !HasPermission(evt.Sender, PermissionUser) {
		log.Printf("[Permissions] Ignored unauthorized command attempt from %s", evt.Sender)
		sendEncryptedNotice(ctx, evt.RoomID, "<b>Доступ запрещен</b>: у вашего аккаунта нет прав на использование моста.")
		return true
	}

	if u == nil {
		u = globalUserManager.GetUserByMXID(evt.Sender, true)
	}

	var client *maxgo.Client
	if u != nil {
		u.mu.RLock()
		client = u.MaxClient
		u.mu.RUnlock()
		if client != nil && !client.IsConnected() {
			client = nil
		}
	}

	c := &commandContext{
		ctx:      ctx,
		u:        u,
		client:   client,
		evt:      evt,
		cmdClean: normalizeCommand(body),
	}

	for _, group := range controlCommandGroups {
		if group.handler(c) {
			return true
		}
	}
	return false
}

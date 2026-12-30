package bridge

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

type packetClientKey struct{}

// Never discard a login for a network failure, proto.state, invalid SMS,
// upload token or a localized error message.
func sessionRejected(pkt *maxgo.Packet) bool {
	if pkt == nil || pkt.Cmd != 3 {
		return false
	}
	payload, _ := pkt.Payload.(map[string]any)
	code, _ := payload["error"].(string)
	msg, _ := payload["message"].(string)
	if code == "auth.token-invalid" {
		return true
	}
	switch pkt.Opcode {
	case maxgo.OpcodeLoginToken, maxgo.OpcodeAuth, maxgo.OpcodeSessionAuth:
		return code == "login.token" || code == "login.token-invalid" || code == "login.token-expired" || code == "FAIL_LOGIN_TOKEN" || msg == "FAIL_LOGIN_TOKEN" || strings.HasPrefix(msg, "FAIL_LOGIN_TOKEN:")
	}
	return false
}

const loginHint = "В чате с MAX Ботом отправьте <code>Вход +7XXXXXXXXXX</code> со своим номером."
const recoveryHint = "Отправьте MAX Боту <code>Восстановить</code> и следуйте подсказкам для повторного входа. Номер вводить заново не нужно."

func (u *User) sessionStatus() (icon, text string) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.Token == "" {
		if u.MaxViewerID != 0 {
			if u.Phone != "" {
				return "🔴", "MAX отклонил сессию. " + recoveryHint
			}
			return "🔴", "MAX отклонил сессию. " + loginHint
		}
		return "🔴", "Требуется вход. " + loginHint
	}
	if u.MaxClient == nil || !u.MaxClient.IsConnected() {
		return "🟡", "Связи с MAX нет. Сессия сохранена. Повторный вход пока не нужен."
	}
	if !u.MaxClient.IsReady() {
		return "🟡", "Ожидаю подтверждения входа от MAX."
	}
	return "🟢", "Вход подтверждён"
}

// Keep viewer, phone and device binding for recovery, including after a
// restart. A missing token prevents startup from retrying a rejected login.
func (u *User) expireSession(client *maxgo.Client) {
	u.mu.Lock()
	if client == nil || u.MaxClient != client || u.Token == "" {
		u.mu.Unlock()
		return
	}
	u.stopClientLocked()
	u.cancelPending(0)
	u.IsAuthed = false
	u.Token = ""
	room, phone := u.ControlRoomID, u.Phone
	err := u.saveToDBLocked()
	u.mu.Unlock()
	if err != nil {
		log.Printf("[MAX Auth] Failed to save expired session (%T)", err)
	}
	hint := loginHint
	if phone != "" {
		hint = recoveryHint
	}
	if room != "" {
		sendEncryptedMessage(context.Background(), room, "<b>MAX отклонил сохранённую сессию.</b><br/>Мост приостановил передачу сообщений. Комнаты сохранены.<br/>"+hint)
	}
}

func (u *User) noteOffline(client *maxgo.Client) {
	delay := AppConfig.Bridge.DisconnectNoticeDelay
	if delay <= 0 {
		delay = 30 * time.Second
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.MaxClient != client || client.IsReady() || u.Token == "" || u.disconnectNotified || u.disconnectTimer != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		u.mu.Lock()
		if u.MaxClient != client || u.disconnectTimer != timer {
			u.mu.Unlock()
			return
		}
		u.disconnectTimer = nil
		if client.IsReady() || u.Token == "" {
			u.mu.Unlock()
			return
		}
		u.disconnectNotified = true
		room := u.ControlRoomID
		u.mu.Unlock()
		if room != "" {
			sendEncryptedNotice(context.Background(), room, "Нет связи с MAX. Мост повторяет подключение. Повторно входить пока не нужно. Проверить состояние можно командой <code>Статус</code>.")
		}
	})
	u.disconnectTimer = timer
}

func (u *User) noteReady(client *maxgo.Client) {
	u.mu.Lock()
	if u.MaxClient != client || !client.IsReady() || u.Token == "" {
		u.mu.Unlock()
		return
	}
	pending, recovered, room := u.loginPending, u.disconnectNotified, u.ControlRoomID
	if u.disconnectTimer != nil {
		u.disconnectTimer.Stop()
		u.disconnectTimer = nil
	}
	u.disconnectNotified = false
	u.loginPending = false
	u.mu.Unlock()
	if room != "" {
		if pending {
			sendEncryptedNotice(context.Background(), room, "<b>MAX подтвердил вход.</b> Мост подключён.")
			go maybePromptVerificationForUser(context.Background(), room, u.MXID)
		} else if recovered {
			sendEncryptedNotice(context.Background(), room, "Связь с MAX восстановлена. Вход подтверждён.")
		}
	}
	u.FlushOutbox(context.Background())
}

// Do not send a new login code on a transient outage or a repeated command.
func (u *User) recoverSession(ctx context.Context, sender id.UserID, room id.RoomID) string {
	if u == nil || sender != u.MXID || room == "" || room != u.GetControlRoom() {
		return "Восстановление доступно только в вашем личном чате с MAX Ботом."
	}
	if getCDPSession(sender) != nil {
		return "Вход уже начат. Следуйте подсказкам бота или отправьте <code>Отмена</code>."
	}
	u.mu.RLock()
	phone, token, client := u.Phone, u.Token, u.MaxClient
	u.mu.RUnlock()
	if token != "" {
		if client != nil && client.IsReady() {
			return "Связь с MAX работает. Повторный вход не требуется."
		}
		if client == nil {
			_ = u.StartClient(context.Background())
		}
		return "Мост подключается с сохранённой сессией. Проверить связь можно командой <code>Статус</code>."
	}
	if phone == "" {
		return loginHint
	}
	// Reserve the flow before returning to Matrix so a double tap cannot
	// cancel a pending challenge or request a second code.
	cdpSessionsMu.Lock()
	if cdpSessions[sender] != nil {
		cdpSessionsMu.Unlock()
		return "Вход уже начат. Следуйте подсказкам бота."
	}
	u.mu.RLock()
	stale := u.Token != "" || u.Phone != phone || u.ControlRoomID != room
	u.mu.RUnlock()
	if stale || ctx.Err() != nil {
		cdpSessionsMu.Unlock()
		return "Состояние изменилось. Отправьте <code>Статус</code>."
	}
	task, cancel := context.WithCancel(context.Background())
	sess := &cdpLoginSession{cancel: cancel}
	cdpSessions[sender] = sess
	cdpSessionsMu.Unlock()
	go runBrowserAuth(task, cancel, sess, u, phone, false, sender)
	return ""
}

// Do not install a different MAX identity into the existing Matrix portals.
// Commit the replacement before disconnecting a working client.
func (u *User) installLogin(sess *cdpLoginSession, viewer int64, phone, token string) string {
	if u == nil || viewer <= 0 || token == "" {
		return "MAX не подтвердил данные профиля. Повторите вход."
	}
	cdpSessionsMu.Lock()
	defer cdpSessionsMu.Unlock()
	if cdpSessions[u.MXID] != sess || sess == nil {
		return ""
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.MaxViewerID != 0 && u.MaxViewerID != viewer {
		return "MAX вернул другой аккаунт. Чтобы не смешивать переписку, мост сохранил прежнюю привязку. Войдите с прежним номером."
	}
	oldToken, oldViewer, oldPhone, oldDevice, oldAuthed := u.Token, u.MaxViewerID, u.Phone, u.DeviceID, u.IsAuthed
	u.Token, u.MaxViewerID, u.Phone, u.IsAuthed = token, viewer, phone, true
	if u.DeviceID == "" {
		u.DeviceID = generateMaxDeviceID()
	}
	if err := u.saveToDBLocked(); err != nil {
		u.Token, u.MaxViewerID, u.Phone, u.DeviceID, u.IsAuthed = oldToken, oldViewer, oldPhone, oldDevice, oldAuthed
		return "Не удалось сохранить вход. Проверьте доступность базы моста."
	}
	u.stopClientLocked()
	u.loginPending = true
	return ""
}

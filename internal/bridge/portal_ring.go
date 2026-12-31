package bridge

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Signalling only. This probe cannot accept MAX calls, open microphones,
// grant room permissions, invite users, or relay media.
var rtcMember = event.Type{Type: "org.matrix.msc3401.call.member", Class: event.StateEventType}
var rtcNotification = event.Type{Type: "org.matrix.msc4075.rtc.notification", Class: event.MessageEventType}

type portalRing struct {
	owner, ghost, bot id.UserID
	room              id.RoomID
	key               string
}

func (r portalRing) member(service string) map[string]any {
	return map[string]any{
		"application": "m.call", "call_id": "", "scope": "m.room", "device_id": senderDeviceID,
		"membershipID": string(r.ghost) + ":" + string(senderDeviceID), "expires": 35000, "m.call.intent": "audio",
		"focus_active":   map[string]string{"type": "livekit", "focus_selection": "multi_sfu"},
		"foci_preferred": []map[string]string{{"type": "livekit", "livekit_alias": string(r.room), "livekit_service_url": service}},
	}
}

// A bridged contact may not have permission to notify @room. Address
// only the portal owner, inside the encrypted event.
func (r portalRing) ringContent(parent id.EventID, now time.Time, remaining time.Duration) map[string]any {
	return map[string]any{
		"slot_id": "m.call#ROOM", "msc4354_sticky_key": "m.call#ROOM", "notification_type": "ring",
		"m.mentions":   event.Mentions{UserIDs: []id.UserID{r.owner}},
		"m.relates_to": map[string]any{"event_id": parent, "rel_type": "m.reference"},
		"sender_ts":    now.UnixMilli(), "lifetime": remaining.Milliseconds(), "m.call.intent": "audio",
	}
}

// Check the authoritative state, including invitations. Before publication
// there must be no call. Afterwards only our exact membership is acceptable.
func (r portalRing) safeState(state []*event.Event, expected id.EventID) bool {
	joined := map[id.UserID]bool{r.owner: false, r.bot: false, r.ghost: false}
	if len(joined) != 3 || r.owner == "" || r.ghost == "" || r.bot == "" {
		return false
	}
	var encrypted, private, allowed, found bool
	for _, e := range state {
		if e == nil || e.StateKey == nil || e.RoomID != r.room {
			return false
		}
		c := e.Content.Raw
		switch e.Type.Type {
		case "m.room.member":
			if c["membership"] == "join" || c["membership"] == "invite" || c["membership"] == "knock" {
				uid := id.UserID(*e.StateKey)
				if _, ok := joined[uid]; !ok || c["membership"] != "join" {
					return false
				}
				joined[uid] = true
			}
		case "m.room.encryption":
			encrypted = *e.StateKey == "" && c["algorithm"] == string(id.AlgorithmMegolmV1)
		case "m.room.join_rules":
			private = *e.StateKey == "" && c["join_rule"] == "invite"
		case "m.room.power_levels":
			levels, _ := c["events"].(map[string]any)
			allowed = *e.StateKey == "" && levels[rtcMember.Type] == float64(0)
		case rtcMember.Type, "m.call.member", "io.element.call.member", "org.matrix.msc3401.call":
			if len(c) == 0 {
				continue
			}
			if expected == "" || found || !r.ours(e, expected) {
				return false
			}
			found = true
		}
	}
	return encrypted && private && allowed && joined[r.owner] && joined[r.bot] && joined[r.ghost] && found == (expected != "")
}

func (r portalRing) ours(e *event.Event, expected id.EventID) bool {
	return expected != "" && e.ID == expected && e.RoomID == r.room && e.Type.Type == rtcMember.Type && e.Sender == r.ghost && e.StateKey != nil && *e.StateKey == r.key && e.Content.Raw["device_id"] == string(senderDeviceID)
}

func (r portalRing) leave(cli *mautrix.Client, parent id.EventID) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	state, err := cli.StateAsArray(ctx, r.room)
	if err != nil {
		return false
	}
	for _, e := range state {
		if e != nil && r.ours(e, parent) {
			_, err = cli.SendStateEvent(ctx, r.room, rtcMember, r.key, struct{}{})
			return err == nil
		}
	}
	// Never overwrite a replacement call.
	return false
}

func (u *User) currentRing(p *pendingCall) bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return p.ringProbe && u.pendingCall == p && p.ctx.Err() == nil && p.portalService != "" && p.portalService == AppConfig.MAX.PortalRingService && u.ringProbeEnabled() &&
		string(p.room) == AppConfig.MAX.RingProbeRoom && u.callRoomMatchesLocked(p) &&
		u.PortalRooms[p.viewer^p.peer] == p.room && u.PortalChatTypes[p.viewer^p.peer] == "DIALOG"
}

func (u *User) runPortalRing(p *pendingCall, fallback event.MessageEventContent) {
	service := p.portalService
	defer u.finishCall(p)
	stage := "scope"
	defer func() {
		callProbeLog.Printf("portal=%s", stage)
		if stage != "done" && u.currentRing(p) {
			_, err := sendRequiredEvent(p.ctx, p.room, event.EventMessage, fallback, 0)
			callProbeLog.Printf("portal_fallback=%t", err == nil)
		}
	}()
	if !u.currentRing(p) || service == "" || as == nil || cryptoHelper == nil {
		return
	}
	ctx := p.ctx
	r := portalRing{owner: u.MXID, ghost: getGhostMXID(p.peer), bot: as.BotMXID(), room: p.room}
	r.key = "_" + string(r.ghost) + "_" + string(senderDeviceID) + "_m.call"
	if !AppConfig.Bridge.Encryption.signedRoom(r.room, r.owner) || !AppConfig.Sync.EncryptedGhosts {
		return
	}
	cli := as.NewMautrixClient(r.ghost)
	cli.DefaultHTTPRetries = 0
	cli.Log = zerolog.Nop()
	cli.DeviceID = senderDeviceID
	cli.SetAppServiceDeviceID = true
	valid := func(parent id.EventID) bool {
		if !u.currentRing(p) || !linkedSenderDM(ctx, r.room, r.owner) {
			return false
		}
		owner, err := requiredRoomRecipient(ctx, r.room)
		if err != nil || owner != r.owner {
			return false
		}
		state, err := cli.StateAsArray(ctx, r.room)
		return err == nil && r.safeState(state, parent) && u.currentRing(p)
	}
	stage = "preflight"
	if !valid("") {
		return
	}
	stage = r.withMembership(ctx, cli, service, func(parent id.EventID) string {
		if !valid(parent) {
			return "recheck"
		}
		u.mu.Lock()
		p.portalSentAt = time.Now().UnixMilli()
		u.mu.Unlock()
		evtID := r.notify(ctx, parent, func() bool { return valid(parent) })
		if evtID == "" {
			return "notify"
		}
		u.mu.Lock()
		if u.pendingCall == p {
			p.rtcEvent = evtID
		}
		u.mu.Unlock()
		callProbeLog.Print("portal=sent")
		select {
		case <-ctx.Done():
		case <-p.declineRequest:
			u.forwardPortalDecline(p, func() bool { return valid(parent) })
		}
		return "done"
	})
}

// Keep the membership alive only for the lifetime of this ring attempt.
// The callback is never started if the remote end wins the initial delay.
func (r portalRing) withMembership(ctx context.Context, cli *mautrix.Client, service string, ring func(id.EventID) string) string {
	// Do not detach a request that was already cancelled during preflight.
	if ctx.Err() != nil {
		return "cancelled"
	}
	// Once the PUT starts, collect its event ID even if MAX hangs up in flight.
	// Otherwise the state may exist on Synapse without a matching cleanup.
	joinCtx, stopJoin := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	res, err := cli.SendStateEvent(joinCtx, r.room, rtcMember, r.key, r.member(service))
	stopJoin()
	if err != nil || res == nil || res.EventID == "" {
		return "join"
	}
	parent := res.EventID
	defer func() { callProbeLog.Printf("portal_left=%t", r.leave(cli, parent)) }()
	callProbeLog.Print("portal=joined")
	select {
	case <-ctx.Done():
		return "cancelled"
	case <-time.After(4 * time.Second):
	}
	if ctx.Err() != nil {
		return "cancelled"
	}
	return ring(parent)
}

func (r portalRing) notify(ctx context.Context, parent id.EventID, valid func() bool) id.EventID {
	unlock := acquireKeyedMutex(&encryptedSendLocks, string(r.room))
	defer unlock()
	release := acquireKeyedMutex(&senderDeviceLocks, string(r.ghost))
	defer release()
	d, err := senderDeviceFor(ctx, r.ghost)
	if err != nil || d.machine.Client.UserID != r.ghost || d.machine.Client.DeviceID != senderDeviceID {
		return ""
	}
	deadline, ok := ctx.Deadline()
	now := time.Now()
	if !ok || deadline.Sub(now) < 2*time.Second {
		return ""
	}
	enc, err := d.encrypt(ctx, r.room, r.owner, rtcNotification, r.ringContent(parent, now, deadline.Sub(now)))
	if err != nil || enc == nil || enc.Algorithm != id.AlgorithmMegolmV1 || len(enc.MegolmCiphertext) == 0 ||
		enc.RelatesTo == nil || enc.RelatesTo.EventID != parent || !valid() || ctx.Err() != nil || time.Until(deadline) < time.Second {
		return ""
	}
	res, err := d.machine.Client.SendMessageEvent(ctx, r.room, event.EventEncrypted, enc)
	if err != nil || res == nil {
		return ""
	}
	return res.EventID
}

// The SDK may restore a relation from the outer event. A matching reference
// alone is never authorization. Also check the decrypted type, device, timing,
// active owner and original MAX login. The worker rechecks live room state.
func (u *User) observePortalDecline(evt *event.Event, cid int64) bool {
	if u == nil || evt == nil || evt.Type.Type != "org.matrix.msc4310.rtc.decline" || evt.ID == "" || evt.StateKey != nil ||
		!evt.Mautrix.WasEncrypted || evt.Mautrix.TrustState <= id.TrustStateUnset || evt.Sender != u.MXID || !u.ringProbeEnabled() {
		return false
	}
	rel, _ := evt.Content.Raw["m.relates_to"].(map[string]any)
	parent, _ := rel["event_id"].(string)
	if parent == "" || rel["rel_type"] != "m.reference" {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.pendingCall
	if p == nil || !p.ringProbe || p.portalService == "" || p.portalService != AppConfig.MAX.PortalRingService ||
		p.ctx.Err() != nil || p.observedDecline || p.rtcEvent != id.EventID(parent) || p.room != evt.RoomID ||
		string(p.room) != AppConfig.MAX.RingProbeRoom || cid != p.viewer^p.peer || u.PortalRooms[cid] != p.room || u.PortalChatTypes[cid] != "DIALOG" || !u.callRoomMatchesLocked(p) {
		return false
	}
	eligible := p.authorizedDecline(evt)
	callProbeLog.Printf("portal_eligible=%t", eligible)
	if !eligible {
		return false
	}
	p.observedDecline = true
	if p.declineRequest != nil {
		p.declineRequest <- struct{}{}
	}
	return true
}

func (p *pendingCall) authorizedDecline(evt *event.Event) bool {
	d := evt.Mautrix.TrustSource
	now := time.Now().UnixMilli()
	return !p.portalAnswered && p.portalSentAt > 0 && evt.Timestamp >= p.portalSentAt-1000 &&
		evt.Timestamp >= now-10000 && evt.Timestamp <= now+3000 && !evt.Mautrix.ForwardedKeys &&
		evt.Mautrix.TrustState >= id.TrustStateCrossSignedTOFU && d != nil &&
		d.DeviceID != "" && d.UserID == evt.Sender && !d.Deleted
}

// A decline on a second device must not interrupt an answered call, even
// after the first device has left and the room looks idle again.
func (u *User) markPortalAnswer(evt *event.Event) {
	if evt.Sender != u.MXID || len(evt.Content.Raw) == 0 || !u.ringProbeEnabled() {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if p := u.pendingCall; p != nil && p.portalService != "" && p.room == evt.RoomID {
		p.portalAnswered = true
	}
}

func (u *User) forwardPortalDecline(p *pendingCall, valid func() bool) {
	if !AppConfig.MAX.PortalRingDecline || !u.currentRing(p) || !valid() {
		return
	}
	u.mu.Lock()
	ok := u.pendingCall == p && p.ringProbe && p.observedDecline && !p.portalAnswered &&
		!p.claimed && p.decline != nil && p.rtcEvent != "" && p.ctx.Err() == nil &&
		u.callRoomMatchesLocked(p) && u.ringProbeEnabled() && AppConfig.MAX.PortalRingDecline
	if ok {
		p.claimed = true
	}
	u.mu.Unlock()
	if !ok {
		return
	}
	err := p.decline(p.ctx)
	callProbeLog.Printf("portal_ack=%t", err == nil)
}

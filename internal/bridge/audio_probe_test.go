package bridge

import (
	"context"
	"testing"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestExplicitAudioReply(t *testing.T) {
	u, evt := setupDeclineTest(t)
	AppConfig.MAX.ExperimentalCallDeclineFor = ""
	AppConfig.MAX.CallProbeFor = string(u.MXID)
	AppConfig.MAX.CallProbeUntil = time.Now().Add(time.Minute)
	AppConfig.MAX.RingProbeRoom = string(testRing.room)
	evt.RoomID = testRing.room
	evt.ID = "$reply"
	evt.Timestamp = time.Now().UnixMilli()
	evt.Mautrix.TrustState = id.TrustStateVerified
	evt.Mautrix.TrustSource = &id.Device{UserID: u.MXID, DeviceID: "phone"}
	msg := evt.Content.AsMessage()
	msg.Body = "> quoted\n\n!Тестзвука"
	cid := u.MaxViewerID ^ 7101
	u.PortalRooms[cid] = evt.RoomID
	u.PortalChatTypes[cid] = "DIALOG"
	p := u.offerCallDecline(callNotice{caller: 7101, conversation: dmConversation}, testRing.room)
	if p == nil {
		t.Fatal("missing call")
	}
	defer u.finishCall(p)
	p.audio = func(context.Context) error { return nil }
	p.audioOffered = time.Now()
	u.bindCall(p, "$ring")
	if u.claimAudioProbe(evt) != nil {
		t.Fatal("off by default")
	}
	AppConfig.MAX.AudioProbe = true
	for _, edit := range []func(*event.Event){
		func(e *event.Event) { e.Mautrix.WasEncrypted = false },
		func(e *event.Event) { e.Mautrix.TrustSource = nil },
		func(e *event.Event) { e.Mautrix.ForwardedKeys = true },
		func(e *event.Event) { e.Mautrix.TrustState = id.TrustStateUnknownDevice },
		func(e *event.Event) { e.Sender = "@other:example.org" },
		func(e *event.Event) { e.RoomID = "!elsewhere" },
		func(e *event.Event) { e.Timestamp -= 20000 },
	} {
		x := *evt
		edit(&x)
		if u.claimAudioProbe(&x) != nil {
			t.Fatal("unexpected permission")
		}
	}
	msg.RelatesTo.InReplyTo.EventID = "$old"
	if u.claimAudioProbe(evt) != nil {
		t.Fatal("stale reply")
	}
	msg.RelatesTo.InReplyTo.EventID = "$ring"
	msg.NewContent = &event.MessageEventContent{}
	if u.claimAudioProbe(evt) != nil {
		t.Fatal("edit")
	}
	msg.NewContent = nil
	if u.claimAudioProbe(evt) != p || u.claimAudioProbe(evt) != nil {
		t.Fatal("must allow only once")
	}
}

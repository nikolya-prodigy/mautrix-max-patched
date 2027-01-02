package bridge

import (
	"context"
	"testing"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestExplicitAudioReply(t *testing.T) {
	t.Run("reply", func(t *testing.T) { checkExplicitAudio(t, false) })
	t.Run("number", func(t *testing.T) { checkExplicitAudio(t, true) })
}
func checkExplicitAudio(t *testing.T, useCode bool) {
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
	if got, _ := u.claimAudioProbe(evt); got != nil {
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
		if got, _ := u.claimAudioProbe(&x); got != nil {
			t.Fatal("unexpected permission")
		}
	}
	msg.RelatesTo.InReplyTo.EventID = "$old"
	if got, _ := u.claimAudioProbe(evt); got != nil {
		t.Fatal("stale reply")
	}
	msg.RelatesTo.InReplyTo.EventID = "$ring"
	msg.NewContent = &event.MessageEventContent{}
	if got, _ := u.claimAudioProbe(evt); got != nil {
		t.Fatal("edit")
	}
	msg.NewContent = nil
	p.audioCode = newAudioCode()
	if len(p.audioCode) != 6 {
		t.Fatal("missing number")
	}
	if useCode {
		msg.RelatesTo = nil
		msg.Body = "!тестзвука"
		if got, reason := u.claimAudioProbe(evt); got != nil || reason != audioMissing {
			t.Fatal("unbound request")
		}
		msg.Body += " 000000"
		if got, reason := u.claimAudioProbe(evt); got != nil || reason != audioMismatch {
			t.Fatal("wrong number")
		}
		msg.Body = "!Тестзвука " + p.audioCode
		p.audioOffered = time.Now().Add(-31 * time.Second)
		if got, reason := u.claimAudioProbe(evt); got != nil || reason != audioExpired {
			t.Fatal("too late")
		}
		p.audioOffered = time.Now()
	}
	first, _ := u.claimAudioProbe(evt)
	second, reason := u.claimAudioProbe(evt)
	if first != p || second != nil || reason != audioClaimed {
		t.Fatal("must allow only once")
	}
}

func TestLiveAnswerScope(t *testing.T) {
	u, evt := setupDeclineTest(t)
	AppConfig.MAX.ExperimentalCallDeclineFor = ""
	AppConfig.MAX.CallProbeFor = string(u.MXID)
	AppConfig.MAX.CallProbeUntil = time.Now().Add(2 * time.Minute)
	AppConfig.MAX.RingProbeRoom = string(testRing.room)
	cid := u.MaxViewerID ^ 7101
	u.PortalRooms[cid] = testRing.room
	u.PortalChatTypes[cid] = "DIALOG"
	p := u.offerCallDecline(callNotice{caller: 7101, conversation: dmConversation}, testRing.room)
	if p == nil {
		t.Fatal("missing call")
	}
	defer u.finishCall(p)
	AppConfig.MAX.AudioProbe = true
	AppConfig.MAX.LiveAudioProbe = true
	p.audio = func(context.Context) error { t.Fatal("unexpected answer"); return nil }
	p.live = true
	p.audioOffered = time.Now()
	if u.liveReady(p, true) {
		t.Fatal("no bound notification")
	}
	p.notice = "$ring"
	p.audioOffered = time.Now().Add(-callReplyWindow)
	if u.liveReady(p, true) {
		t.Fatal("expired answer")
	}
	p.audioOffered = time.Now()
	evt.RoomID = testRing.room
	evt.ID = "$reply"
	evt.Timestamp = time.Now().UnixMilli()
	evt.Mautrix.TrustState = id.TrustStateVerified
	evt.Mautrix.TrustSource = &id.Device{UserID: u.MXID, DeviceID: "phone"}
	evt.Content.AsMessage().Body = "!Тестзвука"
	if got, _ := u.claimAudioProbe(evt); got != nil {
		t.Fatal("manual command in live mode")
	}
	u.PortalIgnored[cid] = true
	if u.liveReady(p, true) {
		t.Fatal("disabled portal")
	}
	delete(u.PortalIgnored, cid)
	if !u.liveReady(p, false) || p.claimed || !u.liveReady(p, true) || u.liveReady(p, true) {
		t.Fatal("expected exactly one answer")
	}
	u.finishCall(p)
	if u.currentAudioProbe(p) {
		t.Fatal("ended call")
	}
}

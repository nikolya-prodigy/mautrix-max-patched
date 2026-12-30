package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/id"
)

func deliveryFixture(t *testing.T) (*User, OutboxItem) {
	t.Helper()
	t.Setenv("CRYPTO_PASSPHRASE", "test-only-delivery-secret")
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true, OutboxTTLSeconds: 900})
	AppConfig.Bridge.Encryption.Require = true
	u.DB = initTestDB(t)
	const room = "!group:example.test"
	u.PortalRooms[-7] = room
	u.SavePortal(-7)
	t.Cleanup(func() { DeleteRoomChatIDMapping(room) })
	return u, OutboxItem{Type: OutboxTypeText, RoomID: room, ChatID: -7, MatrixEvtID: "$first", Text: "private test message"}
}
func TestDeliveryRestart(t *testing.T) {
	u, item := deliveryFixture(t)
	for i := 0; i < 3; i++ {
		item.MatrixEvtID = id.EventID(fmt.Sprintf("$%d", i))
		for j := 0; j < 2; j++ {
			added, err := u.saveDelivery(item, time.Now())
			if err != nil || added != (j == 0) {
				t.Fatal("duplicate enqueue", err)
			}
		}
	}
	r, err := u.nextDelivery()
	if err != nil || len(r.payload) == 0 || bytes.Contains(r.payload, []byte(item.Text)) {
		t.Fatal("plaintext or missing payload", err)
	}
	r.Room = "!other:test"
	if _, err := r.open(); err == nil {
		t.Fatal("ciphertext moved")
	}
	if err = u.drainDelivery(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	restored := NewUser(&DBUser{MXID: u.MXID, MaxViewerID: 1, IsAuthed: true}, u.DB)
	var count atomic.Int32
	send := func(got OutboxItem) error {
		expected := fmt.Sprintf("$%d", count.Add(1)-1)
		if string(got.MatrixEvtID) != expected || got.Text != item.Text {
			t.Error("wrong order")
		}
		return nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Go(func() {
			if err := restored.drainDelivery(t.Context(), send, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if count.Load() != 3 {
		t.Fatal("missing or duplicate", count.Load())
	}
	var remaining int
	if err = u.DB.db.QueryRow("SELECT COUNT(*) FROM max_outbox WHERE payload IS NOT NULL").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("retained content", err)
	}
	if got := restored.deliveryStatus(item.RoomID, -7, "$1"); got != deliveryText("accepted") {
		t.Fatal(got)
	}
	if got := restored.deliveryStatus("!other:test", -7, "$1"); got == deliveryText("accepted") {
		t.Fatal("cross-room status")
	}
}

func TestDeliveryTerminalStates(t *testing.T) {
	for _, test := range []string{"expired", "cancel", "hidden", "account", "lost", "rejected", "interrupted", "key", "wrong-target"} {
		t.Run(test, func(t *testing.T) {
			u, item := deliveryFixture(t)
			now := time.Now()
			if test == "expired" {
				now = now.Add(-time.Hour)
			}
			if test == "wrong-target" {
				item.Type = OutboxTypeReply
				item.TargetEventID = "$wrong"
				_ = u.DB.SaveMessageMapping(10, "!another:test", "$wrong", 0, "")
			}
			if ok, err := u.saveDelivery(item, now); err != nil || !ok {
				t.Fatal(err)
			}
			want := "cancelled"
			calls := 0
			switch test {
			case "expired":
				want = "expired"
			case "cancel":
				if ok, err := u.cancelEvent(item.RoomID, -7, item.MatrixEvtID); err != nil || !ok {
					t.Fatal(err)
				}
			case "hidden":
				u.PortalIgnored[-7] = true
				u.SavePortal(-7)
				u.PortalIgnored[-7] = false
			case "account":
				u.MaxViewerID++
			case "lost":
				calls = 1
				want = "unknown"
			case "rejected":
				calls = 1
				want = "rejected"
			case "key":
				t.Setenv("CRYPTO_PASSPHRASE", "different secret")
				want = "failed"
			case "wrong-target":
				want = "failed"
			case "interrupted":
				r, err := u.nextDelivery()
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := r.transition(u.DB, "sending"); err != nil || !ok {
					t.Fatal(err)
				}
				want = "unknown"
			}
			n := 0
			for i := 0; i < 2; i++ {
				err := u.drainDelivery(t.Context(), func(OutboxItem) error {
					n++
					if test == "rejected" {
						return maxgo.ErrRejected
					}
					return errors.New("sensitive")
				}, func(_ id.RoomID, s string) {
					if strings.Contains(s, "sensitive") {
						t.Fatal("leaked error")
					}
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			var got string
			if err := u.DB.db.QueryRow("SELECT state FROM max_outbox WHERE payload IS NULL").Scan(&got); err != nil || n != calls || got != want {
				t.Fatal("outcome", got, n, err)
			}
		})
	}
}

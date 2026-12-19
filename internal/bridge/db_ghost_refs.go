package bridge

import (
	"fmt"
	"log"
	"strings"

	"maunium.net/go/mautrix/id"
)

// These are additive safety references, not an address book. Never infer a
// removal from an incomplete contact list. A profile lookup by another bridge
// user protects that profile even when no DM has been opened yet.
func (u *User) recordContactRefs(items []interface{}, viewer int64) {
	if u == nil || u.DB == nil || !AppConfig.Sync.TrackGhostUsage {
		return
	}
	if err := u.saveContactRefs(items, viewer); err != nil {
		log.Printf("[Ghost usage] Failed to save contact references: %v", err)
		u.invalidateContactSnapshot()
	}
}

func (u *User) invalidateContactSnapshot() {
	if u == nil || u.DB == nil {
		return
	}
	if _, err := u.DB.db.Exec("DELETE FROM max_ghost_refs WHERE receiver_mxid=$1 AND kind='login'", u.MXID); err != nil {
		log.Printf("[Ghost usage] Failed to invalidate contact snapshot: %v", err)
	}
}

func (u *User) saveContactRefs(items []interface{}, viewer int64) error {
	if viewer == 0 && len(items) == 0 {
		return nil
	}
	tx, err := u.DB.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	kind := "profile"
	if viewer > 0 {
		kind = "contact"
	}
	// Keep parameter counts bounded for SQLite and PostgreSQL.
	for len(items) > 0 {
		n := min(200, len(items))
		values := make([]string, 0, n)
		args := make([]any, 0, n*3)
		for _, raw := range items[:n] {
			entry, _ := raw.(map[string]interface{})
			uid := parseMaxInt64(entry["id"])
			if uid <= 0 {
				return fmt.Errorf("invalid contact ID in MAX response")
			}
			i := len(args)
			values = append(values, fmt.Sprintf("($%d,$%d,$%d,0,'')", i+1, i+2, i+3))
			args = append(args, uid, u.MXID, kind)
		}
		items = items[n:]
		if len(values) > 0 {
			_, err = tx.Exec("INSERT INTO max_ghost_refs (user_id,receiver_mxid,kind,chat_id,room_id) VALUES "+strings.Join(values, ",")+" ON CONFLICT DO NOTHING", args...)
			if err != nil {
				return err
			}
		}
	}
	// The login marker proves that we have seen a contact list for this
	// particular MAX identity, including an explicitly empty list.
	if viewer > 0 {
		_, err = tx.Exec("INSERT INTO max_ghost_refs (user_id,receiver_mxid,kind,chat_id,room_id) VALUES ($1,$2,'login',0,'') ON CONFLICT DO NOTHING", viewer, u.MXID)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Only successful joins to persisted portals establish cleanup candidates.
// Keep this reference after hiding a group so it survives restarts.
func (d *Database) recordGhostJoin(uid int64, room id.RoomID) {
	_, err := d.db.Exec(`INSERT INTO max_ghost_refs (user_id,receiver_mxid,kind,chat_id,room_id)
		SELECT $1,receiver_mxid,'join',chat_id,room_id FROM portals
		WHERE room_id=$2 AND room_id<>'' AND NOT ignored ON CONFLICT DO NOTHING`, uid, room)
	if err != nil {
		log.Printf("[Ghost usage] Failed to save membership reference: %v", err)
	}
}

package bridge

import (
	"database/sql"
	"log"

	"maunium.net/go/mautrix/id"
)

func (d *Database) GetUser(mxid id.UserID) (*DBUser, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, created_at, updated_at FROM users WHERE mxid = $1`
	if d.dialect == "sqlite3" {
		query = `SELECT mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, created_at, updated_at FROM users WHERE mxid = ?`
	}

	u := &DBUser{}
	var ctrl, space string
	err := d.db.QueryRow(query, string(mxid)).Scan(
		&u.MXID, &u.MaxViewerID, &u.Phone, &u.Token, &u.DeviceID,
		&ctrl, &space, &u.IsAuthed, &u.CreatedAt, &u.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	u.ControlRoomID = id.RoomID(ctrl)
	u.SpaceRoomID = id.RoomID(space)
	return u, nil
}

func (d *Database) GetAllUsers() ([]*DBUser, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, created_at, updated_at FROM users`
	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []*DBUser
	for rows.Next() {
		u := &DBUser{}
		var ctrl, space string
		if err := rows.Scan(
			&u.MXID, &u.MaxViewerID, &u.Phone, &u.Token, &u.DeviceID,
			&ctrl, &space, &u.IsAuthed, &u.CreatedAt, &u.UpdatedAt,
		); err != nil {
			continue
		}
		u.ControlRoomID = id.RoomID(ctrl)
		u.SpaceRoomID = id.RoomID(space)
		users = append(users, u)
	}
	return users, nil
}

func (d *Database) GetAllAuthedUsers() ([]*DBUser, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, created_at, updated_at FROM users WHERE is_authed = TRUE OR (token IS NOT NULL AND token != '')`
	if d.dialect == "sqlite3" {
		query = `SELECT mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, created_at, updated_at FROM users WHERE is_authed = 1 OR (token IS NOT NULL AND token != '')`
	}
	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []*DBUser
	for rows.Next() {
		u := &DBUser{}
		var ctrl, space string
		if err := rows.Scan(
			&u.MXID, &u.MaxViewerID, &u.Phone, &u.Token, &u.DeviceID,
			&ctrl, &space, &u.IsAuthed, &u.CreatedAt, &u.UpdatedAt,
		); err != nil {
			log.Printf("[DB GetAllAuthedUsers Scan Err] %v", err)
			continue
		}
		u.ControlRoomID = id.RoomID(ctrl)
		u.SpaceRoomID = id.RoomID(space)
		users = append(users, u)
	}
	return users, nil
}

func (d *Database) SaveUser(u *DBUser) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	isAuthed := u.IsAuthed
	if !isAuthed && u.Token != "" && u.MaxViewerID != 0 {
		isAuthed = true
	}

	var query string
	if d.dialect == "postgres" {
		query = `
		INSERT INTO users (mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CURRENT_TIMESTAMP)
		ON CONFLICT (mxid) DO UPDATE SET
			max_viewer_id = EXCLUDED.max_viewer_id,
			phone = EXCLUDED.phone,
			token = EXCLUDED.token,
			device_id = EXCLUDED.device_id,
			control_room_id = EXCLUDED.control_room_id,
			space_room_id = EXCLUDED.space_room_id,
			is_authed = CASE WHEN EXCLUDED.token != '' AND EXCLUDED.max_viewer_id != 0 THEN true ELSE EXCLUDED.is_authed END,
			updated_at = CURRENT_TIMESTAMP;`
		_, err := d.db.Exec(query, string(u.MXID), u.MaxViewerID, u.Phone, u.Token, u.DeviceID, string(u.ControlRoomID), string(u.SpaceRoomID), isAuthed)
		return err
	} else {
		query = `
		INSERT INTO users (mxid, max_viewer_id, phone, token, device_id, control_room_id, space_room_id, is_authed, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT (mxid) DO UPDATE SET
			max_viewer_id = excluded.max_viewer_id,
			phone = excluded.phone,
			token = excluded.token,
			device_id = excluded.device_id,
			control_room_id = excluded.control_room_id,
			space_room_id = excluded.space_room_id,
			is_authed = CASE WHEN excluded.token != '' AND excluded.max_viewer_id != 0 THEN 1 ELSE excluded.is_authed END,
			updated_at = CURRENT_TIMESTAMP;`
		_, err := d.db.Exec(query, string(u.MXID), u.MaxViewerID, u.Phone, u.Token, u.DeviceID, string(u.ControlRoomID), string(u.SpaceRoomID), isAuthed)
		return err
	}
}

func (d *Database) GetPortal(chatID int64, receiverMXID id.UserID) (*DBPortal, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE chat_id = $1 AND receiver_mxid = $2`
	if d.dialect == "sqlite3" {
		query = `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE chat_id = ? AND receiver_mxid = ?`
	}

	p := &DBPortal{}
	var rID string
	err := d.db.QueryRow(query, chatID, string(receiverMXID)).Scan(
		&p.ChatID, &p.ReceiverMXID, &rID, &p.Title, &p.Avatar, &p.BadgedAvatar, &p.AvatarHash,
		&p.Topic, &p.ChatType, &p.FirstMsgID, &p.LastMsgID, &p.Ignored,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	p.RoomID = id.RoomID(rID)
	return p, nil
}

func (d *Database) GetPortalByRoomID(roomID id.RoomID) (*DBPortal, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE room_id = $1 LIMIT 1`
	if d.dialect == "sqlite3" {
		query = `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE room_id = ? LIMIT 1`
	}

	p := &DBPortal{}
	var rID string
	err := d.db.QueryRow(query, string(roomID)).Scan(
		&p.ChatID, &p.ReceiverMXID, &rID, &p.Title, &p.Avatar, &p.BadgedAvatar, &p.AvatarHash,
		&p.Topic, &p.ChatType, &p.FirstMsgID, &p.LastMsgID, &p.Ignored,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	p.RoomID = id.RoomID(rID)
	return p, nil
}

func (d *Database) GetPortalByChatID(chatID int64) (*DBPortal, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE chat_id = $1 LIMIT 1`
	if d.dialect == "sqlite3" {
		query = `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE chat_id = ? LIMIT 1`
	}

	p := &DBPortal{}
	var rID string
	err := d.db.QueryRow(query, chatID).Scan(
		&p.ChatID, &p.ReceiverMXID, &rID, &p.Title, &p.Avatar, &p.BadgedAvatar, &p.AvatarHash,
		&p.Topic, &p.ChatType, &p.FirstMsgID, &p.LastMsgID, &p.Ignored,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	p.RoomID = id.RoomID(rID)
	return p, nil
}

func (d *Database) GetAllPortalsForUser(receiverMXID id.UserID) ([]*DBPortal, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE receiver_mxid = $1`
	if d.dialect == "sqlite3" {
		query = `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE receiver_mxid = ?`
	}

	rows, err := d.db.Query(query, string(receiverMXID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var portals []*DBPortal
	for rows.Next() {
		p := &DBPortal{}
		var rID string
		if err := rows.Scan(
			&p.ChatID, &p.ReceiverMXID, &rID, &p.Title, &p.Avatar, &p.BadgedAvatar, &p.AvatarHash,
			&p.Topic, &p.ChatType, &p.FirstMsgID, &p.LastMsgID, &p.Ignored,
		); err != nil {
			continue
		}
		p.RoomID = id.RoomID(rID)
		portals = append(portals, p)
	}
	return portals, nil
}

func (d *Database) GetAllPortals() ([]*DBPortal, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `SELECT chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored FROM portals WHERE room_id != ''`
	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var portals []*DBPortal
	for rows.Next() {
		p := &DBPortal{}
		var rID string
		if err := rows.Scan(
			&p.ChatID, &p.ReceiverMXID, &rID, &p.Title, &p.Avatar, &p.BadgedAvatar, &p.AvatarHash,
			&p.Topic, &p.ChatType, &p.FirstMsgID, &p.LastMsgID, &p.Ignored,
		); err != nil {
			continue
		}
		p.RoomID = id.RoomID(rID)
		portals = append(portals, p)
	}
	return portals, nil
}

// Do not resurrect a removed portal or overwrite concurrent room or title changes.
func (d *Database) updatePortalTitle(cid int64, owner id.UserID, previous, title string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.db.Exec(`UPDATE portals SET title = $1 WHERE chat_id = $2 AND receiver_mxid = $3 AND COALESCE(title, '') = $4`, title, cid, string(owner), previous)
	return err
}

func (d *Database) SavePortal(p *DBPortal) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	var query string
	if d.dialect == "postgres" {
		query = `
		INSERT INTO portals (chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (chat_id, receiver_mxid) DO UPDATE SET
			room_id = EXCLUDED.room_id,
			title = EXCLUDED.title,
			avatar = EXCLUDED.avatar,
			badged_avatar = EXCLUDED.badged_avatar,
			avatar_hash = EXCLUDED.avatar_hash,
			topic = EXCLUDED.topic,
			chat_type = EXCLUDED.chat_type,
			first_msg_id = EXCLUDED.first_msg_id,
			last_msg_id = EXCLUDED.last_msg_id,
			ignored = EXCLUDED.ignored;`
		_, err := d.db.Exec(query, p.ChatID, string(p.ReceiverMXID), string(p.RoomID), p.Title, p.Avatar, p.BadgedAvatar, p.AvatarHash, p.Topic, p.ChatType, p.FirstMsgID, p.LastMsgID, p.Ignored)
		return err
	} else {
		query = `
		INSERT INTO portals (chat_id, receiver_mxid, room_id, title, avatar, badged_avatar, avatar_hash, topic, chat_type, first_msg_id, last_msg_id, ignored)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat_id, receiver_mxid) DO UPDATE SET
			room_id = excluded.room_id,
			title = excluded.title,
			avatar = excluded.avatar,
			badged_avatar = excluded.badged_avatar,
			avatar_hash = excluded.avatar_hash,
			topic = excluded.topic,
			chat_type = excluded.chat_type,
			first_msg_id = excluded.first_msg_id,
			last_msg_id = excluded.last_msg_id,
			ignored = excluded.ignored;`
		_, err := d.db.Exec(query, p.ChatID, string(p.ReceiverMXID), string(p.RoomID), p.Title, p.Avatar, p.BadgedAvatar, p.AvatarHash, p.Topic, p.ChatType, p.FirstMsgID, p.LastMsgID, p.Ignored)
		return err
	}
}

func (d *Database) DeletePortal(chatID int64, receiverMXID id.UserID) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if _, err := d.db.Exec(`DELETE FROM max_history_checkpoints WHERE chat_id=$1 AND receiver_mxid=$2`, chatID, receiverMXID); err != nil {
		return err
	}
	query := `DELETE FROM portals WHERE chat_id = $1 AND receiver_mxid = $2`
	if d.dialect == "sqlite3" {
		query = `DELETE FROM portals WHERE chat_id = ? AND receiver_mxid = ?`
	}
	_, err := d.db.Exec(query, chatID, string(receiverMXID))
	return err
}

func (d *Database) DeleteAllPortalsForUser(receiverMXID id.UserID) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if _, err := d.db.Exec(`DELETE FROM max_history_checkpoints WHERE receiver_mxid=$1`, receiverMXID); err != nil {
		return err
	}
	query := `DELETE FROM portals WHERE receiver_mxid = $1`
	if d.dialect == "sqlite3" {
		query = `DELETE FROM portals WHERE receiver_mxid = ?`
	}
	_, err := d.db.Exec(query, string(receiverMXID))
	return err
}

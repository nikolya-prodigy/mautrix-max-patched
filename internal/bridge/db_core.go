package bridge

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
	"maunium.net/go/mautrix/id"
)

type DBUser struct {
	MXID          id.UserID `json:"mxid"`
	MaxViewerID   int64     `json:"max_viewer_id"`
	Phone         string    `json:"phone"`
	Token         string    `json:"token"`
	DeviceID      string    `json:"device_id"`
	ControlRoomID id.RoomID `json:"control_room_id"`
	SpaceRoomID   id.RoomID `json:"space_room_id"`
	IsAuthed      bool      `json:"is_authed"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type DBPortal struct {
	ChatID       int64     `json:"chat_id"`
	ReceiverMXID id.UserID `json:"receiver_mxid"`
	RoomID       id.RoomID `json:"room_id"`
	Title        string    `json:"title"`
	Avatar       string    `json:"avatar"`
	BadgedAvatar string    `json:"badged_avatar"`
	AvatarHash   string    `json:"avatar_hash"`
	Topic        string    `json:"topic"`
	ChatType     string    `json:"chat_type"`
	FirstMsgID   int64     `json:"first_msg_id"`
	LastMsgID    int64     `json:"last_msg_id"`
	Ignored      bool      `json:"ignored"`
}

type Database struct {
	db      *sql.DB
	dialect string // "postgres" or "sqlite3"
	mu      sync.RWMutex
}

var globalDB *Database

func InitDatabase(uri string) (*Database, error) {
	var dialect, connStr string
	uri = strings.TrimSpace(uri)

	if strings.HasPrefix(uri, "postgres://") || strings.HasPrefix(uri, "postgresql://") {
		dialect = "postgres"
		connStr = uri
	} else {
		dialect = "sqlite3"
		connStr = strings.TrimPrefix(uri, "sqlite:")
		connStr = strings.TrimPrefix(connStr, "sqlite3:")
		connStr = strings.TrimPrefix(connStr, "file:")
		if connStr == "" {
			connStr = "/data/mautrix-max.db"
		}
		// Enable foreign keys and WAL mode for SQLite.
		if !strings.Contains(connStr, "?") {
			connStr += "?_foreign_keys=on&_journal_mode=WAL"
		}
	}

	log.Printf("[Database Init] Connecting to %s (dialect: %s)...", maskConnStr(connStr, dialect), dialect)
	sqlDB, err := sql.Open(dialect, connStr)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)

	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("database ping failed: %w", err)
	}

	d := &Database{
		db:      sqlDB,
		dialect: dialect,
	}

	if err := d.createSchema(); err != nil {
		return nil, fmt.Errorf("failed to create database schema: %w", err)
	}

	globalDB = d
	log.Printf("[Database Init] Database schema initialized successfully.")
	return d, nil
}

func maskConnStr(connStr, dialect string) string {
	if dialect == "postgres" {
		parts := strings.Split(connStr, "@")
		if len(parts) == 2 {
			return "...@" + parts[1]
		}
	}
	return connStr
}

func (d *Database) createSchema() error {
	var usersQuery, portalsQuery, mappingsQuery, contactsQuery, pollsQuery string

	if d.dialect == "postgres" {
		usersQuery = `
		CREATE TABLE IF NOT EXISTS users (
			mxid TEXT PRIMARY KEY,
			max_viewer_id BIGINT DEFAULT 0,
			phone TEXT DEFAULT '',
			token TEXT DEFAULT '',
			device_id TEXT DEFAULT '',
			control_room_id TEXT DEFAULT '',
			space_room_id TEXT DEFAULT '',
			is_authed BOOLEAN DEFAULT FALSE,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);`

		portalsQuery = `
		CREATE TABLE IF NOT EXISTS portals (
			chat_id BIGINT,
			receiver_mxid TEXT,
			room_id TEXT DEFAULT '',
			title TEXT DEFAULT '',
			avatar TEXT DEFAULT '',
			badged_avatar TEXT DEFAULT '',
			avatar_hash TEXT DEFAULT '',
			topic TEXT DEFAULT '',
			chat_type TEXT DEFAULT '',
			first_msg_id BIGINT DEFAULT 0,
			last_msg_id BIGINT DEFAULT 0,
			ignored BOOLEAN DEFAULT FALSE,
			PRIMARY KEY (chat_id, receiver_mxid)
		);`

		mappingsQuery = `
		CREATE TABLE IF NOT EXISTS message_mappings (
			max_msg_id BIGINT,
			room_id TEXT,
			matrix_event_id TEXT,
			chat_id BIGINT DEFAULT 0,
			sender_mxid TEXT DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (max_msg_id, room_id)
		);`

		contactsQuery = `
		CREATE TABLE IF NOT EXISTS contacts (
			user_id BIGINT PRIMARY KEY,
			display_name TEXT DEFAULT '',
			avatar_url TEXT DEFAULT '',
			avatar_mxc TEXT DEFAULT '',
			presence_status INTEGER DEFAULT 0,
			last_seen TIMESTAMP,
			presence_updated_at TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);`

		pollsQuery = `
		CREATE TABLE IF NOT EXISTS active_polls (
			message_id BIGINT PRIMARY KEY,
			chat_id BIGINT NOT NULL,
			poll_id BIGINT NOT NULL,
			sender_id BIGINT DEFAULT 0,
			matrix_event_id TEXT DEFAULT '',
			last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);`
	} else {
		// SQLite
		usersQuery = `
		CREATE TABLE IF NOT EXISTS users (
			mxid TEXT PRIMARY KEY,
			max_viewer_id INTEGER DEFAULT 0,
			phone TEXT DEFAULT '',
			token TEXT DEFAULT '',
			device_id TEXT DEFAULT '',
			control_room_id TEXT DEFAULT '',
			space_room_id TEXT DEFAULT '',
			is_authed INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`

		portalsQuery = `
		CREATE TABLE IF NOT EXISTS portals (
			chat_id INTEGER,
			receiver_mxid TEXT,
			room_id TEXT DEFAULT '',
			title TEXT DEFAULT '',
			avatar TEXT DEFAULT '',
			badged_avatar TEXT DEFAULT '',
			avatar_hash TEXT DEFAULT '',
			topic TEXT DEFAULT '',
			chat_type TEXT DEFAULT '',
			first_msg_id INTEGER DEFAULT 0,
			last_msg_id INTEGER DEFAULT 0,
			ignored INTEGER DEFAULT 0,
			PRIMARY KEY (chat_id, receiver_mxid)
		);`

		mappingsQuery = `
		CREATE TABLE IF NOT EXISTS message_mappings (
			max_msg_id INTEGER,
			room_id TEXT,
			matrix_event_id TEXT,
			chat_id INTEGER DEFAULT 0,
			sender_mxid TEXT DEFAULT '',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (max_msg_id, room_id)
		);`

		contactsQuery = `
		CREATE TABLE IF NOT EXISTS contacts (
			user_id INTEGER PRIMARY KEY,
			display_name TEXT DEFAULT '',
			avatar_url TEXT DEFAULT '',
			avatar_mxc TEXT DEFAULT '',
			presence_status INTEGER DEFAULT 0,
			last_seen DATETIME,
			presence_updated_at DATETIME,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`

		pollsQuery = `
		CREATE TABLE IF NOT EXISTS active_polls (
			message_id INTEGER PRIMARY KEY,
			chat_id INTEGER NOT NULL,
			poll_id INTEGER NOT NULL,
			sender_id INTEGER DEFAULT 0,
			matrix_event_id TEXT DEFAULT '',
			last_seen DATETIME DEFAULT CURRENT_TIMESTAMP
		);`
	}

	// Keep ownership separate from the shared profile cache. A lookup alone
	// is not proof that a user was registered or joined a portal.
	const refsQuery = `CREATE TABLE IF NOT EXISTS max_ghost_refs (
		user_id BIGINT NOT NULL,
		receiver_mxid TEXT NOT NULL,
		kind TEXT NOT NULL,
		chat_id BIGINT NOT NULL,
		room_id TEXT NOT NULL,
		PRIMARY KEY (user_id, receiver_mxid, kind, chat_id, room_id)
	)`
	const senderLimitsQuery = `CREATE TABLE IF NOT EXISTS max_group_sender_limits (
		receiver_mxid TEXT NOT NULL,
		viewer_id BIGINT NOT NULL,
		chat_id BIGINT NOT NULL,
		sender_limit INTEGER NOT NULL CHECK(sender_limit >= -1),
		PRIMARY KEY (receiver_mxid, viewer_id, chat_id)
	)`
	sequence := "INTEGER PRIMARY KEY AUTOINCREMENT"
	if d.dialect == "postgres" {
		sequence = "BIGSERIAL PRIMARY KEY"
	}
	outboxQuery := `CREATE TABLE IF NOT EXISTS max_outbox (
 seq ` + sequence + `,
 receiver_mxid TEXT NOT NULL,viewer_id BIGINT NOT NULL,
 room_id TEXT NOT NULL,chat_id BIGINT NOT NULL,event_id TEXT NOT NULL,
 created_ms BIGINT NOT NULL,expires_ms BIGINT NOT NULL,
 state TEXT NOT NULL,payload BYTEA,
 UNIQUE(receiver_mxid,event_id)
 )`
	const outboxIndex = `CREATE INDEX IF NOT EXISTS max_outbox_pending ON max_outbox(receiver_mxid,seq) WHERE state IN ('pending','sending')`
	const historyQuery = `CREATE TABLE IF NOT EXISTS max_history_checkpoints (
 receiver_mxid TEXT NOT NULL,
 viewer_id BIGINT NOT NULL,
 chat_id BIGINT NOT NULL,
 room_id TEXT NOT NULL,
 since_ms BIGINT NOT NULL,
 checked_ms BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (receiver_mxid, chat_id)
 )`
	const sendersQuery = `CREATE TABLE IF NOT EXISTS max_group_senders (
		receiver_mxid TEXT NOT NULL,
		chat_id BIGINT NOT NULL,
		user_id BIGINT NOT NULL,
		PRIMARY KEY (receiver_mxid, chat_id, user_id)
	)`
	for _, q := range []string{usersQuery, portalsQuery, mappingsQuery, contactsQuery, pollsQuery, refsQuery, sendersQuery, senderLimitsQuery, historyQuery, outboxQuery, outboxIndex} {
		if _, err := d.db.Exec(q); err != nil {
			return fmt.Errorf("query error (%s): %w", q, err)
		}
	}

	// Schema migrations for avatar_mxc, presence columns on contacts, and avatar_hash on portals.
	if d.dialect == "postgres" {
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN IF NOT EXISTS avatar_mxc TEXT DEFAULT '';`)
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN IF NOT EXISTS presence_status INTEGER DEFAULT 0;`)
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN IF NOT EXISTS last_seen TIMESTAMP;`)
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN IF NOT EXISTS presence_updated_at TIMESTAMP;`)
		_, _ = d.db.Exec(`ALTER TABLE portals ADD COLUMN IF NOT EXISTS avatar_hash TEXT DEFAULT '';`)
	} else {
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN avatar_mxc TEXT DEFAULT '';`)
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN presence_status INTEGER DEFAULT 0;`)
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN last_seen DATETIME;`)
		_, _ = d.db.Exec(`ALTER TABLE contacts ADD COLUMN presence_updated_at DATETIME;`)
		_, _ = d.db.Exec(`ALTER TABLE portals ADD COLUMN avatar_hash TEXT DEFAULT '';`)
	}

	indices := []string{
		`CREATE INDEX IF NOT EXISTS idx_message_mappings_event ON message_mappings(matrix_event_id);`,
		`CREATE INDEX IF NOT EXISTS idx_message_mappings_room_max ON message_mappings(room_id, max_msg_id);`,
		`CREATE INDEX IF NOT EXISTS idx_message_mappings_chat_max ON message_mappings(chat_id, max_msg_id);`,
		`CREATE INDEX IF NOT EXISTS idx_portals_room ON portals(room_id);`,
		`CREATE INDEX IF NOT EXISTS idx_active_polls_poll_id ON active_polls(poll_id);`,
		`CREATE INDEX IF NOT EXISTS idx_active_polls_chat_id ON active_polls(chat_id);`,
	}
	for _, idx := range indices {
		if _, err := d.db.Exec(idx); err != nil {
			log.Printf("[Database Init] Warning creating index: %v", err)
		}
	}
	return nil
}

func (d *Database) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.db != nil {
		return d.db.Close()
	}
	return nil
}

// AutoMigrateFromJSON imports legacy JSON state files (session, control, portals, polls) into the database.
func (d *Database) AutoMigrateFromJSON(adminMXID id.UserID) {
	if adminMXID == "" {
		return
	}

	existingUser, err := d.GetUser(adminMXID)
	if err != nil {
		log.Printf("[AutoMigrate] Check user err: %v", err)
	}

	sessionPath := "/data/session.json"
	if _, err := os.Stat(sessionPath); os.IsNotExist(err) {
		sessionPath = "session.json"
	}
	if data, err := os.ReadFile(sessionPath); err == nil {
		var sess struct {
			Token       string `json:"token"`
			ViewerID    int64  `json:"viewer_id"`
			DeviceID    string `json:"device_id"`
			Phone       string `json:"phone"`
			ControlRoom string `json:"control_room"`
			SpaceRoom   string `json:"space_room"`
		}
		if err := json.Unmarshal(data, &sess); err == nil && sess.Token != "" {
			// An existing database row may represent a revoked session or an explicit logout.
			if existingUser == nil {
				u := &DBUser{
					MXID:          adminMXID,
					MaxViewerID:   sess.ViewerID,
					Phone:         sess.Phone,
					Token:         sess.Token,
					DeviceID:      sess.DeviceID,
					ControlRoomID: id.RoomID(sess.ControlRoom),
					SpaceRoomID:   id.RoomID(sess.SpaceRoom),
					IsAuthed:      true,
				}
				if err := d.SaveUser(u); err == nil {
					log.Printf("[AutoMigrate] Migrated session.json -> Database for user %s (viewer_id=%d)", adminMXID, sess.ViewerID)
					existingUser = u
				}
			}
		}
		_ = os.Rename(sessionPath, sessionPath+".bak")
	}

	controlPath := "/data/control.json"
	if _, err := os.Stat(controlPath); os.IsNotExist(err) {
		controlPath = "control.json"
	}
	if data, err := os.ReadFile(controlPath); err == nil {
		var ctrl struct {
			ControlRoomID string `json:"control_room_id"`
			SpaceRoomID   string `json:"space_room_id"`
		}
		if err := json.Unmarshal(data, &ctrl); err == nil {
			if existingUser != nil {
				changed := false
				if ctrl.ControlRoomID != "" && existingUser.ControlRoomID == "" {
					existingUser.ControlRoomID = id.RoomID(ctrl.ControlRoomID)
					changed = true
				}
				if ctrl.SpaceRoomID != "" && existingUser.SpaceRoomID == "" {
					existingUser.SpaceRoomID = id.RoomID(ctrl.SpaceRoomID)
					changed = true
				}
				if changed {
					_ = d.SaveUser(existingUser)
					log.Printf("[AutoMigrate] Migrated control.json -> Database for user %s", adminMXID)
				}
			}
		}
		_ = os.Rename(controlPath, controlPath+".bak")
	}

	portalsPath := "/data/portals.json"
	if _, err := os.Stat(portalsPath); os.IsNotExist(err) {
		portalsPath = "portals.json"
	}
	if data, err := os.ReadFile(portalsPath); err == nil {
		var portalsMap map[string]PortalEntry
		if err := json.Unmarshal(data, &portalsMap); err == nil && len(portalsMap) > 0 {
			count := 0
			for cidStr, p := range portalsMap {
				var chatID int64
				fmt.Sscanf(cidStr, "%d", &chatID)
				if chatID == 0 {
					continue
				}
				dbPortal := &DBPortal{
					ChatID:       chatID,
					ReceiverMXID: adminMXID,
					RoomID:       p.RoomID,
					Title:        p.Title,
					Avatar:       p.Avatar,
					BadgedAvatar: p.BadgedAvatar,
					Topic:        p.Topic,
					ChatType:     p.ChatType,
					FirstMsgID:   p.FirstMsgID,
					LastMsgID:    p.LastMsgID,
					Ignored:      p.Ignored,
				}
				if err := d.SavePortal(dbPortal); err == nil {
					count++
				}
			}
			log.Printf("[AutoMigrate] Migrated %d portals from portals.json -> Database for user %s", count, adminMXID)
		}
		_ = os.Rename(portalsPath, portalsPath+".bak")
	}

	pollsPath := "/data/polls.json"
	if _, err := os.Stat(pollsPath); os.IsNotExist(err) {
		pollsPath = "polls.json"
	}
	if data, err := os.ReadFile(pollsPath); err == nil {
		var pollsList []ActivePollItem
		if err := json.Unmarshal(data, &pollsList); err == nil && len(pollsList) > 0 {
			count := 0
			for _, item := range pollsList {
				if item.MessageID != 0 && item.PollID != 0 {
					if err := d.SaveActivePoll(item); err == nil {
						count++
					}
				}
			}
			log.Printf("[AutoMigrate] Migrated %d polls from polls.json -> Database", count)
		}
		_ = os.Rename(pollsPath, pollsPath+".bak")
	}
}

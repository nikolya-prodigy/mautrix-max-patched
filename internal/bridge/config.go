package bridge

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"maunium.net/go/mautrix/id"
)

type HomeserverConfig struct {
	Address    string `yaml:"address"`
	Domain     string `yaml:"domain"`
	AdminToken string `yaml:"admin_token"`
}

type AppserviceConfig struct {
	Address     string `yaml:"address"`
	ID          string `yaml:"id"`
	BotLocal    string `yaml:"bot_local"`
	BotDeviceID string `yaml:"bot_device_id"`
	BotAvatar   string `yaml:"bot_avatar"`
	ASToken     string `yaml:"as_token"`
	HSToken     string `yaml:"hs_token"`
}

type MaxConfig struct {
	LiveAudioProbe             bool      `yaml:"live_audio_probe,omitempty"`
	AudioProbe                 bool      `yaml:"audio_probe,omitempty"`
	PortalRingDecline          bool      `yaml:"portal_ring_decline,omitempty"`
	PortalRingService          string    `yaml:"portal_ring_service,omitempty"`
	RingProbeRoom              string    `yaml:"ring_probe_room,omitempty"`
	CallProbeFor               string    `yaml:"call_probe_for,omitempty"`
	CallProbeUntil             time.Time `yaml:"call_probe_until,omitempty"`
	ExperimentalCallDeclineFor string    `yaml:"experimental_call_decline_for,omitempty"`
	WSURL                      string    `yaml:"ws_url"`
	AppKey                     string    `yaml:"app_key"`
	AppVersion                 string    `yaml:"app_version,omitempty"`
}

type SyncConfig struct {
	EncryptedGhosts        bool `yaml:"encrypted_ghosts,omitempty"`
	GroupSenderLimit       *int `yaml:"group_sender_limit,omitempty"`
	IsolateContacts        bool `yaml:"isolate_contacts,omitempty"`
	TrackGhostUsage        bool `yaml:"track_ghost_usage,omitempty"`
	AutoCreateDMsOnMessage bool `yaml:"auto_create_dms_on_message,omitempty"`
	OutboxTTLSeconds       int  `yaml:"outbox_ttl_seconds,omitempty"`
	CatchupLimit           int  `yaml:"catchup_limit,omitempty"`
	ManualPortals          bool `yaml:"manual_portals,omitempty"`
	LazyGhosts             bool `yaml:"lazy_ghosts,omitempty"`
	CreateDMs              bool `yaml:"create_dms"`
	CreateGroups           bool `yaml:"create_groups"`
	CreateChannels         bool `yaml:"create_channels"`
	Limit                  int  `yaml:"limit"`
	InitialHistoryCount    int  `yaml:"initial_history_count"`
}

func (s *SyncConfig) useLazyGhosts() bool {
	return s.ManualPortals || s.LazyGhosts
}

type EncryptionConfig struct {
	SignedSenderGroups bool   `yaml:"signed_sender_groups,omitempty"`
	SignedSenderDMs    bool   `yaml:"signed_sender_dms,omitempty"`
	SignedSenderRoom   string `yaml:"signed_sender_room,omitempty"`
	SignedSenderOwner  string `yaml:"signed_sender_owner,omitempty"`
	Require            bool   `yaml:"require,omitempty"`
	Allow              bool   `yaml:"allow"`
	Default            bool   `yaml:"default"`
	Passphrase         string `yaml:"passphrase,omitempty"`
	MinTrustLevel      string `yaml:"min_trust_level,omitempty"`
	AllowKeySharing    *bool  `yaml:"allow_key_sharing,omitempty"`
}

func (e EncryptionConfig) ParseMinTrustState() id.TrustState {
	level := strings.TrimSpace(strings.ToLower(e.MinTrustLevel))
	if level == "" || level == "unverified" || level == "unset" {
		return id.TrustStateUnset
	}
	return id.ParseTrustState(level)
}

func (e EncryptionConfig) IsKeySharingAllowed() bool {
	if e.AllowKeySharing == nil {
		return false
	}
	return *e.AllowKeySharing
}

func redactSecret(secret string) string {
	if secret == "" {
		return "<empty>"
	}
	return fmt.Sprintf("<redacted len=%d>", len(secret))
}

func isPlaceholderSecret(val string) bool {
	v := strings.TrimSpace(strings.ToLower(val))
	switch v {
	case "", "your_as_token_here", "your_hs_token_here", "max_as_token_secret_12345", "max_hs_token_secret_12345", "changeme", "change_me":
		return true
	default:
		return false
	}
}

func (c *Config) ResolveCryptoPassphrase() string {
	if envPass := strings.TrimSpace(os.Getenv("CRYPTO_PASSPHRASE")); envPass != "" {
		return envPass
	}
	if c != nil {
		return strings.TrimSpace(c.Bridge.Encryption.Passphrase)
	}
	return ""
}

func (c *Config) Validate() error {
	return c.ValidateWithOverrides("", "")
}

func (c *Config) ValidateWithOverrides(homeserverURL, appserviceURL string) error {
	if c == nil {
		return fmt.Errorf("config is nil")
	}

	if c.MAX.LiveAudioProbe && !c.MAX.AudioProbe {
		return fmt.Errorf("live_audio_probe requires audio_probe")
	}
	if c.MAX.AudioProbe && (c.MAX.PortalRingService != "" || c.MAX.RingProbeRoom == "" || c.MAX.ExperimentalCallDeclineFor != "" || c.MAX.CallProbeUntil.After(time.Now().Add(20*time.Minute))) {
		return fmt.Errorf("max.audio_probe requires an isolated, timed room probe (at most 20 minutes) without MatrixRTC or decline")
	}
	if c.MAX.PortalRingDecline && c.MAX.PortalRingService == "" {
		return fmt.Errorf("max.portal_ring_decline requires a scoped portal ring probe")
	}
	if service := c.MAX.PortalRingService; service != "" {
		v, err := url.Parse(service)
		if err != nil || v.Scheme != "https" || v.Hostname() == "" || v.User != nil || v.RawQuery != "" || v.Fragment != "" || c.MAX.RingProbeRoom == "" || !c.Sync.EncryptedGhosts || !c.Bridge.Encryption.signedRoom(id.RoomID(c.MAX.RingProbeRoom), id.UserID(c.MAX.CallProbeFor)) {
			return fmt.Errorf("max.portal_ring_service requires an HTTPS focus and a signed, scoped DM probe")
		}
	}
	if room := c.MAX.RingProbeRoom; room != "" && (!strings.HasPrefix(room, "!") || len(room) < 2 || c.MAX.CallProbeFor == "" || c.MAX.ExperimentalCallDeclineFor != "") {
		return fmt.Errorf("max.ring_probe_room requires one room ID, a timed owner probe and disabled call decline")
	}
	if user := c.MAX.CallProbeFor; user != "" {
		local, server, err := id.UserID(user).Parse()
		if err != nil || local == "" || server == "" || c.MAX.CallProbeUntil.IsZero() ||
			!c.Bridge.Encryption.Require || !c.Sync.ManualPortals ||
			(c.MAX.ExperimentalCallDeclineFor != "" && c.MAX.ExperimentalCallDeclineFor != user) {
			return fmt.Errorf("max.call_probe_for requires a single matching owner, call_probe_until, encryption.require and manual_portals")
		}
	}
	if user := c.MAX.ExperimentalCallDeclineFor; user != "" {
		if local, server, err := id.UserID(user).Parse(); err != nil || local == "" || server == "" || !c.Bridge.Encryption.Require || !c.Sync.ManualPortals {
			return fmt.Errorf("max.experimental_call_decline_for requires one Matrix user ID, bridge.encryption.require and sync.manual_portals")
		}
	}

	hsURL := strings.TrimSpace(os.Getenv("HOMESERVER_URL"))
	if hsURL == "" {
		hsURL = strings.TrimSpace(homeserverURL)
	}
	if hsURL == "" {
		hsURL = strings.TrimSpace(c.Homeserver.Address)
	}
	if hsURL == "" {
		return fmt.Errorf("homeserver.address (or HOMESERVER_URL) is required")
	}

	domain := strings.TrimSpace(os.Getenv("HOMESERVER_DOMAIN"))
	if domain == "" {
		domain = strings.TrimSpace(c.Homeserver.Domain)
	}
	if domain == "" {
		return fmt.Errorf("homeserver.domain (or HOMESERVER_DOMAIN) is required")
	}

	asToken := strings.TrimSpace(os.Getenv("APPSERVICE_AS_TOKEN"))
	if asToken == "" {
		asToken = strings.TrimSpace(c.Appservice.ASToken)
	}
	if isPlaceholderSecret(asToken) {
		return fmt.Errorf("appservice.as_token (or APPSERVICE_AS_TOKEN) must be set to a real secret token")
	}

	hsToken := strings.TrimSpace(os.Getenv("APPSERVICE_HS_TOKEN"))
	if hsToken == "" {
		hsToken = strings.TrimSpace(c.Appservice.HSToken)
	}
	if isPlaceholderSecret(hsToken) {
		return fmt.Errorf("appservice.hs_token (or APPSERVICE_HS_TOKEN) must be set to a real secret token")
	}

	dbURI := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURI == "" {
		dbURI = strings.TrimSpace(c.Bridge.Database)
	}
	if dbURI == "" {
		return fmt.Errorf("bridge.database (or DATABASE_URL) is required")
	}

	if c.Bridge.Encryption.Allow {
		pass := c.ResolveCryptoPassphrase()
		if isPlaceholderSecret(pass) || pass == "mautrix-max-db-key-secret-12345" {
			return fmt.Errorf("bridge.encryption.passphrase (or CRYPTO_PASSPHRASE) must be set when encryption is enabled")
		}
	}

	return nil
}

type BridgeConfig struct {
	Database                string            `yaml:"database"`
	Permissions             map[string]string `yaml:"permissions"`
	Encryption              EncryptionConfig  `yaml:"encryption"`
	AvatarBadge             bool              `yaml:"avatar_badge"`
	DisplayNameSuffix       string            `yaml:"displayname_suffix"`
	DisconnectNoticeDelay   time.Duration     `yaml:"disconnect_notice_delay"`
	MaxVideoSizeMB          int               `yaml:"max_video_size_mb"`
	MaxVideoDuration        time.Duration     `yaml:"max_video_duration"`
	PreserveDeletedMessages bool              `yaml:"preserve_deleted_messages"`
}

type LoggingConfig struct {
	Level  string `yaml:"level,omitempty"`
	Format string `yaml:"format,omitempty"`
}

type Config struct {
	Homeserver HomeserverConfig `yaml:"homeserver"`
	Appservice AppserviceConfig `yaml:"appservice"`
	Bridge     BridgeConfig     `yaml:"bridge"`
	Logging    LoggingConfig    `yaml:"logging,omitempty"`
	MAX        MaxConfig        `yaml:"max"`
	Sync       SyncConfig       `yaml:"sync"`
}

type configYAML struct {
	Homeserver HomeserverConfig `yaml:"homeserver"`
	Appservice AppserviceConfig `yaml:"appservice"`
	Bridge     bridgeConfigYAML `yaml:"bridge"`
	Logging    LoggingConfig    `yaml:"logging,omitempty"`
	MAX        MaxConfig        `yaml:"max"`
	Sync       SyncConfig       `yaml:"sync"`
}

type bridgeConfigYAML struct {
	Database                string            `yaml:"database"`
	Permissions             map[string]string `yaml:"permissions"`
	Encryption              EncryptionConfig  `yaml:"encryption"`
	AvatarBadge             bool              `yaml:"avatar_badge"`
	DisplayNameSuffix       string            `yaml:"displayname_suffix"`
	DisconnectNoticeDelay   string            `yaml:"disconnect_notice_delay"`
	MaxVideoSizeMB          int               `yaml:"max_video_size_mb"`
	MaxVideoDuration        string            `yaml:"max_video_duration"`
	PreserveDeletedMessages bool              `yaml:"preserve_deleted_messages"`
}

var (
	AppConfig  Config
	configLock sync.RWMutex
	configPath string
)

func LoadConfig(path string) error {
	configLock.Lock()
	defer configLock.Unlock()

	// Parse into a copy so a failed reload cannot turn off manual portals.
	cfg := AppConfig

	// Defaults
	cfg.Bridge.PreserveDeletedMessages = true
	cfg.Bridge.AvatarBadge = true
	cfg.Bridge.DisconnectNoticeDelay = 30 * time.Second
	cfg.Bridge.MaxVideoSizeMB = 50
	cfg.Bridge.MaxVideoDuration = 10 * time.Minute
	cfg.Sync.OutboxTTLSeconds = 0
	cfg.Sync.CatchupLimit = 0
	cfg.MAX.LiveAudioProbe = false
	cfg.MAX.AudioProbe = false
	cfg.MAX.PortalRingDecline = false
	cfg.MAX.PortalRingService = ""
	cfg.MAX.RingProbeRoom = ""
	cfg.MAX.CallProbeFor = ""
	cfg.MAX.CallProbeUntil = time.Time{}
	cfg.MAX.ExperimentalCallDeclineFor = ""
	cfg.Sync.ManualPortals = false
	cfg.Bridge.Encryption.Require = false
	cfg.Bridge.Encryption.SignedSenderRoom = ""
	cfg.Bridge.Encryption.SignedSenderGroups = false
	cfg.Bridge.Encryption.SignedSenderDMs = false
	cfg.Bridge.Encryption.SignedSenderOwner = ""
	cfg.Sync.EncryptedGhosts = false
	cfg.Sync.IsolateContacts = false
	cfg.Sync.AutoCreateDMsOnMessage = false
	cfg.Sync.TrackGhostUsage = false
	cfg.Sync.LazyGhosts = false
	cfg.Sync.GroupSenderLimit = nil
	cfg.Sync.Limit = 20
	cfg.Sync.InitialHistoryCount = 10
	cfg.Logging.Level = "info"
	cfg.Logging.Format = "console"

	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("[Config] Could not read %s: %v", path, err)
		return err
	}

	if err := yaml.Unmarshal(data, &cfg); err != nil {
		log.Printf("[Config] Error unmarshaling %s: %v", path, err)
		return err
	}

	if enc := cfg.Bridge.Encryption; enc.Require && (!enc.Allow || !enc.Default || enc.IsKeySharingAllowed()) {
		return fmt.Errorf("bridge.encryption.require needs allow and default enabled and allow_key_sharing disabled")
	}
	if n := cfg.Sync.OutboxTTLSeconds; n < 0 || n > 86400 || (n > 0 && (!cfg.Sync.ManualPortals || !cfg.Bridge.Encryption.Require || isPlaceholderSecret(cfg.ResolveCryptoPassphrase()))) {
		return fmt.Errorf("sync.outbox_ttl_seconds must be 0..86400 and requires manual_portals, encryption.require and a crypto passphrase when enabled")
	}
	if n := cfg.Sync.CatchupLimit; n < 0 || n > 500 || (n > 0 && (!cfg.Sync.ManualPortals || !cfg.Bridge.Encryption.Require)) {
		return fmt.Errorf("sync.catchup_limit must be 0..500 and requires manual_portals and encryption.require when enabled")
	}
	if cfg.Sync.AutoCreateDMsOnMessage && !cfg.Sync.ManualPortals {
		return fmt.Errorf("sync.auto_create_dms_on_message requires sync.manual_portals: true")
	}
	if limit := cfg.Sync.GroupSenderLimit; limit != nil && (*limit < 0 || !cfg.Sync.ManualPortals) {
		return fmt.Errorf("sync.group_sender_limit must be non-negative and requires sync.manual_portals: true")
	}
	if e := cfg.Bridge.Encryption; e.SignedSenderGroups || e.SignedSenderDMs || e.SignedSenderRoom != "" || e.SignedSenderOwner != "" {
		oneRoom := strings.HasPrefix(e.SignedSenderRoom, "!") && len(e.SignedSenderRoom) > 1
		allLinked := e.SignedSenderDMs || e.SignedSenderGroups
		if (allLinked && e.SignedSenderRoom != "") || (!allLinked && !oneRoom) {
			return fmt.Errorf("select a single signed DM or enable linked DMs and/or groups")
		}
		if _, _, err := id.UserID(e.SignedSenderOwner).Parse(); err != nil || !cfg.Sync.EncryptedGhosts || !e.Allow || !e.Require || e.IsKeySharingAllowed() {
			return fmt.Errorf("signed senders require an owner, encrypted ghosts, required encryption and disabled key requests")
		}
	}
	if cfg.Sync.EncryptedGhosts && (!cfg.Sync.ManualPortals || !cfg.Sync.IsolateContacts || !cfg.Sync.TrackGhostUsage || !cfg.Bridge.Encryption.Require || cfg.Sync.GroupSenderLimit == nil) {
		return fmt.Errorf("sync.encrypted_ghosts requires manual_portals, isolate_contacts, track_ghost_usage, an explicit group_sender_limit and bridge.encryption.require")
	}
	if cfg.Sync.IsolateContacts && !cfg.Sync.ManualPortals {
		return fmt.Errorf("sync.isolate_contacts requires sync.manual_portals: true")
	}

	if cfg.Bridge.DisconnectNoticeDelay <= 0 {
		cfg.Bridge.DisconnectNoticeDelay = 30 * time.Second
	}
	if cfg.Bridge.MaxVideoSizeMB <= 0 {
		cfg.Bridge.MaxVideoSizeMB = 50
	}
	if cfg.Bridge.MaxVideoDuration <= 0 {
		cfg.Bridge.MaxVideoDuration = 10 * time.Minute
	}
	if cfg.Appservice.BotDeviceID == "" {
		cfg.Appservice.BotDeviceID = "MAX_BRIDGE_BOT"
	}
	if cfg.Sync.Limit <= 0 {
		cfg.Sync.Limit = 20
	}
	if cfg.Sync.InitialHistoryCount <= 0 {
		cfg.Sync.InitialHistoryCount = 10
	}

	AppConfig = cfg
	configPath = path
	log.Printf("[Config] Loaded configuration from %s (preserve_deleted=%t, avatar_badge=%t, max_video=%dMB)",
		path, AppConfig.Bridge.PreserveDeletedMessages, AppConfig.Bridge.AvatarBadge, AppConfig.Bridge.MaxVideoSizeMB)
	return nil
}

func ReloadConfig() error {
	configLock.RLock()
	p := configPath
	configLock.RUnlock()

	if p == "" {
		p = "config.yaml"
	}
	return LoadConfig(p)
}

func SaveConfig(path string) error {
	configLock.Lock()
	defer configLock.Unlock()

	if path == "" {
		path = configPath
	}
	if path == "" {
		path = "config.yaml"
	}

	cfgYAML := configYAML{
		Homeserver: AppConfig.Homeserver,
		Appservice: AppConfig.Appservice,
		Bridge: bridgeConfigYAML{
			Database:                AppConfig.Bridge.Database,
			Permissions:             AppConfig.Bridge.Permissions,
			Encryption:              AppConfig.Bridge.Encryption,
			AvatarBadge:             AppConfig.Bridge.AvatarBadge,
			DisplayNameSuffix:       AppConfig.Bridge.DisplayNameSuffix,
			DisconnectNoticeDelay:   AppConfig.Bridge.DisconnectNoticeDelay.String(),
			MaxVideoSizeMB:          AppConfig.Bridge.MaxVideoSizeMB,
			MaxVideoDuration:        AppConfig.Bridge.MaxVideoDuration.String(),
			PreserveDeletedMessages: AppConfig.Bridge.PreserveDeletedMessages,
		},
		Logging: AppConfig.Logging,
		MAX:     AppConfig.MAX,
		Sync:    AppConfig.Sync,
	}

	data, err := yaml.Marshal(&cfgYAML)
	if err != nil {
		return fmt.Errorf("failed to marshal config to yaml: %w", err)
	}

	if err := writePrivateYAML(path, data); err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	log.Printf("[Config] Successfully saved updated configuration to %s", path)
	return nil
}

func GetAdminLocalpart() string {
	if u := os.Getenv("MAX_ADMIN_USER"); u != "" {
		return u
	}
	if AppConfig.Bridge.Permissions != nil {
		for key, level := range AppConfig.Bridge.Permissions {
			if strings.ToLower(level) == "admin" && strings.HasPrefix(key, "@") {
				parts := strings.SplitN(key[1:], ":", 2)
				if len(parts) == 2 && parts[0] != "" {
					return parts[0]
				}
			}
		}
	}
	return "admin"
}

func GetAdminMXID() id.UserID {
	if AppConfig.Bridge.Permissions != nil {
		for key, level := range AppConfig.Bridge.Permissions {
			if strings.ToLower(level) == "admin" && strings.HasPrefix(key, "@") {
				return id.UserID(key)
			}
		}
	}
	domain := AppConfig.Homeserver.Domain
	if as != nil && as.HomeserverDomain != "" {
		domain = as.HomeserverDomain
	}
	if domain == "" {
		domain = DefaultHomeserverDomain
	}
	return id.UserID(fmt.Sprintf("@%s:%s", GetAdminLocalpart(), domain))
}

func GetBotAvatarMXC() string {
	if AppConfig.Appservice.BotAvatar != "" {
		return AppConfig.Appservice.BotAvatar
	}
	return BotAvatarMXC
}

type SessionData struct {
	Token    string `json:"token"`
	ViewerID int64  `json:"viewer_id"`
	DeviceID string `json:"device_id,omitempty"`
}

// PortalEntry holds persisted metadata for a single bridged portal room.
type PortalEntry struct {
	RoomID       id.RoomID `json:"room_id"`
	Title        string    `json:"title,omitempty"`
	Avatar       string    `json:"avatar,omitempty"`
	BadgedAvatar string    `json:"badged_avatar,omitempty"`
	Topic        string    `json:"topic,omitempty"`
	ChatType     string    `json:"chat_type,omitempty"`
	FirstMsgID   int64     `json:"first_msg_id,omitempty"`
	LastMsgID    int64     `json:"last_msg_id,omitempty"`
	GhostAvatar  string    `json:"ghost_avatar,omitempty"`
	Ignored      bool      `json:"ignored,omitempty"`
}

func getDataFilePath(filename string) string {
	if dir := os.Getenv("DATA_DIR"); dir != "" {
		return dir + "/" + filename
	}
	if _, err := os.Stat("/data"); err == nil {
		return "/data/" + filename
	}
	return filename
}

func loadGhostAvatars() {
	data, err := os.ReadFile(getDataFilePath("ghost_avatars.json"))
	if err != nil {
		return
	}
	var avatars map[int64]string
	if err := json.Unmarshal(data, &avatars); err == nil {
		for uid, av := range avatars {
			ghostAvatars.Store(uid, av)
			if globalDB != nil {
				_ = globalDB.SaveContact(uid, "", av)
			}
		}
		log.Printf("[Ghost Avatars] Migrated %d cached ghost avatars to DB", len(avatars))
		_ = os.Rename(getDataFilePath("ghost_avatars.json"), getDataFilePath("ghost_avatars.json.bak"))
	}
}

func loadContactsFromDB() {
	if globalDB == nil {
		return
	}
	contacts, err := globalDB.GetAllContacts()
	if err != nil {
		log.Printf("[Contacts] Failed to load contacts from DB: %v", err)
		return
	}
	loadedNames := 0
	for uid, c := range contacts {
		if c.DisplayName != "" {
			contactNames.Store(uid, c.DisplayName)
			formattedName := c.DisplayName
			if AppConfig.Bridge.DisplayNameSuffix != "" {
				formattedName = fmt.Sprintf("%s %s", c.DisplayName, AppConfig.Bridge.DisplayNameSuffix)
			}
			ghostDisplayNames.Store(uid, formattedName)
			loadedNames++
		}
		if c.AvatarURL != "" {
			ghostAvatars.Store(uid, c.AvatarURL)
		}
		if c.AvatarMXC != "" {
			ghostAvatarMXCs.Store(uid, c.AvatarMXC)
		}
		if c.PresenceStatus != 0 || !c.LastSeen.IsZero() || !c.PresenceUpdatedAt.IsZero() {
			ghostPresenceCache.Store(uid, &presenceEntry{
				status:     c.PresenceStatus,
				seen:       c.LastSeen,
				lastUpdate: c.PresenceUpdatedAt,
			})
		}
	}
	log.Printf("[Contacts] Loaded %d contacts (%d with display names) from DB", len(contacts), loadedNames)
}

// Both generated files hold secrets. Atomic replacement also fixes the
// permissions of older files and avoids following a predictable temp link.
func writePrivateYAML(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".mautrix-max-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

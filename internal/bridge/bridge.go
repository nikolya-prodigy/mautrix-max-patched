package bridge

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/papaklim/mautrix-max/internal/logging"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/crypto/sql_store_upgrade"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var globalBridge *Bridge

// Bridge encapsulates all bridge components and services.
type Bridge struct {
	Config       *Config
	Logger       zerolog.Logger
	AS           *appservice.AppService
	DB           *Database
	UserManager  *UserManager
	BotClient    *mautrix.Client
	CryptoHelper *cryptohelper.CryptoHelper

	Ctx    context.Context
	Cancel context.CancelFunc
}

// GetBridge returns the global Bridge instance.
func GetBridge() *Bridge {
	return globalBridge
}

// NewBridge creates a new Bridge instance.
func NewBridge(cfg *Config) *Bridge {
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		Config: cfg,
		Ctx:    ctx,
		Cancel: cancel,
	}
	globalBridge = b
	return b
}

// Init initializes all bridge subsystems.
func (b *Bridge) Init(homeserverURL, appserviceURL string, port int, resetE2EE bool) error {
	if b.Config == nil {
		return fmt.Errorf("bridge config is nil")
	}
	if err := b.Config.ValidateWithOverrides(homeserverURL, appserviceURL); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	hsURL := os.Getenv("HOMESERVER_URL")
	if hsURL == "" && homeserverURL != "" {
		hsURL = homeserverURL
	}
	if hsURL == "" {
		hsURL = b.Config.Homeserver.Address
	}

	asURL := os.Getenv("APPSERVICE_URL")
	if asURL == "" && appserviceURL != "" {
		asURL = appserviceURL
	}
	if asURL == "" && b.Config.Appservice.Address != "" {
		asURL = b.Config.Appservice.Address
	}
	if asURL == "" {
		asURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	}

	asToken := os.Getenv("APPSERVICE_AS_TOKEN")
	if asToken == "" {
		asToken = b.Config.Appservice.ASToken
	}

	hsToken := os.Getenv("APPSERVICE_HS_TOKEN")
	if hsToken == "" {
		hsToken = b.Config.Appservice.HSToken
	}

	domain := os.Getenv("HOMESERVER_DOMAIN")
	if domain == "" {
		domain = b.Config.Homeserver.Domain
	}

	botLocal := "maxbot"
	if b.Config != nil && b.Config.Appservice.BotLocal != "" {
		botLocal = b.Config.Appservice.BotLocal
	}

	asID := "max"
	if b.Config != nil && b.Config.Appservice.ID != "" {
		asID = b.Config.Appservice.ID
	}

	reg := &appservice.Registration{
		ID:                  asID,
		URL:                 asURL,
		AppToken:            asToken,
		ServerToken:         hsToken,
		SenderLocalpart:     botLocal,
		SoruEphemeralEvents: true,
		EphemeralEvents:     true,
		MSC3202:             true,
	}

	var err error
	b.AS, err = appservice.CreateFull(appservice.CreateOpts{
		Registration:     reg,
		HomeserverDomain: domain,
		HomeserverURL:    hsURL,
		HostConfig: appservice.HostConfig{
			Hostname: "0.0.0.0",
			Port:     uint16(port),
		},
	})
	if err != nil {
		return fmt.Errorf("failed to initialize Appservice: %w", err)
	}

	b.AS.Registration.EphemeralEvents = true
	b.AS.Registration.SoruEphemeralEvents = true
	b.AS.Registration.MSC3202 = true
	_ = b.AS.SetHomeserverURL(hsURL)

	as = b.AS

	err = b.AS.BotIntent().EnsureRegistered(b.Ctx)
	if err != nil {
		log.Printf("[Appservice Warning] EnsureRegistered: %v", err)
	}

	// Initialize database (PostgreSQL or SQLite).
	dbURI := os.Getenv("DATABASE_URL")
	if dbURI == "" {
		dbURI = b.Config.Bridge.Database
	}
	db, errDB := InitDatabase(dbURI)
	if errDB != nil {
		return fmt.Errorf("failed to initialize database: %w", errDB)
	}
	b.DB = db
	globalDB = db

	adminMXID := GetAdminMXID()
	b.DB.AutoMigrateFromJSON(adminMXID)

	b.UserManager = NewUserManager(b.DB)
	globalUserManager = b.UserManager

	loadGhostAvatars()
	loadContactsFromDB()
	loadMsgMappings()

	b.BotClient = b.AS.BotClient()
	botClient = b.BotClient
	if b.BotClient.UserID == "" {
		b.BotClient.UserID = b.AS.BotMXID()
	}
	if b.BotClient.AccessToken == "" {
		b.BotClient.AccessToken = reg.AppToken
	}

	b.BotClient.SetAppServiceUserID = true
	b.BotClient.DeviceID = getOrRegisterDynamicDeviceID(b.Ctx, b.BotClient)

	if resetE2EE {
		log.Printf("[E2EE Reset] Deleting bot device '%s' from Homeserver to reset E2EE session...", b.BotClient.DeviceID)
		errDel := b.BotClient.DeleteDevice(b.Ctx, b.BotClient.DeviceID, &mautrix.ReqDeleteDevice[any]{})
		if errDel != nil {
			log.Printf("[E2EE Reset Warning] Failed to delete device from server: %v", errDel)
		} else {
			log.Printf("[E2EE Reset] Device deleted from server. Now wiping local crypto.db...")
		}

		errRm := os.Remove(getDataFilePath("crypto.db"))
		if errRm != nil && !os.IsNotExist(errRm) {
			log.Printf("[E2EE Reset Warning] Failed to delete crypto.db: %v", errRm)
		} else if errRm == nil {
			log.Printf("[E2EE Reset] crypto.db deleted locally. Ready for fresh E2EE initialization.")
		}
	}

	ensureDeviceRegistered(b.Ctx, b.BotClient, b.BotClient.DeviceID)
	ensureBotProfile(b.Ctx, b.BotClient)
	b.BotClient.SetAppServiceDeviceID = true

	autoJoinAllInvitedRooms(b.Ctx)

	log.Printf("[BotClient Init] UserID='%s', AccessToken='%s', DeviceID='%s'", b.BotClient.UserID, redactSecret(b.BotClient.AccessToken), b.BotClient.DeviceID)
	if b.BotClient.Syncer == nil {
		b.BotClient.Syncer = mautrix.NewDefaultSyncer()
	}

	cryptoDbPassphrase := b.Config.ResolveCryptoPassphrase()
	if b.Config.Bridge.Encryption.Allow && cryptoDbPassphrase == "" {
		return fmt.Errorf("crypto passphrase is required when encryption is enabled")
	}

	var cryptoStoreTarget any
	if b.DB.dialect == "postgres" {
		log.Printf("[Crypto Init] Initializing PostgreSQL E2EE CryptoStore...")
		dbUtilDB, errWrap := dbutil.NewWithDB(b.DB.db, "postgres")
		if errWrap != nil {
			return fmt.Errorf("failed to wrap database for CryptoHelper: %w", errWrap)
		}

		childDB := dbUtilDB.Child(sql_store_upgrade.VersionTableName, sql_store_upgrade.Table, dbutil.ZeroLogger(b.BotClient.Log))
		if err := childDB.Upgrade(b.Ctx); err != nil {
			return fmt.Errorf("failed to upgrade PostgreSQL crypto schema: %w", err)
		}

		cryptoDbPath := getDataFilePath("crypto.db")
		if err := migrateCryptoSQLiteToPostgres(b.Ctx, cryptoDbPath, b.DB.db); err != nil {
			log.Printf("[Crypto Migration Warning] Failed to migrate crypto.db: %v", err)
		}

		cryptoStoreTarget = dbUtilDB
	} else {
		cryptoDbPath := getDataFilePath("crypto.db")
		cryptoStoreTarget = cryptoDbPath
	}

	b.CryptoHelper, err = cryptohelper.NewCryptoHelper(b.BotClient, []byte(cryptoDbPassphrase), cryptoStoreTarget)
	if err != nil {
		return fmt.Errorf("failed to initialize CryptoHelper: %w", err)
	}
	err = b.CryptoHelper.Init(b.Ctx)
	if err != nil {
		return fmt.Errorf("failed to init CryptoHelper database: %w", err)
	}
	cryptoHelper = b.CryptoHelper
	b.BotClient.Crypto = b.CryptoHelper
	readyEncryptedRooms.Clear()
	signedDevices.Clear()

	zlog := logging.Setup(b.Config.Logging.Level, b.Config.Logging.Format)
	b.Logger = zlog
	if AppConfig.MAX.CallProbeFor != "" && time.Now().Before(AppConfig.MAX.CallProbeUntil) {
		callProbeLog.Print("enabled=true")
	}
	isDebugMode = zlog.GetLevel() <= zerolog.DebugLevel
	b.BotClient.Log = zlog
	machLog := zlog.With().Str("component", "crypto").Logger()
	b.CryptoHelper.Machine().Log = &machLog
	minTrust := b.Config.Bridge.Encryption.ParseMinTrustState()
	b.CryptoHelper.Machine().SendKeysMinTrust = minTrust
	b.CryptoHelper.Machine().ShareKeysMinTrust = minTrust
	if b.Config.Bridge.Encryption.IsKeySharingAllowed() {
		b.CryptoHelper.Machine().AllowKeyShare = func(ctx context.Context, device *id.Device, info event.RequestedKeyInfo) *crypto.KeyShareRejection {
			return nil
		}
	} else {
		b.CryptoHelper.Machine().AllowKeyShare = func(ctx context.Context, device *id.Device, info event.RequestedKeyInfo) *crypto.KeyShareRejection {
			return &crypto.KeyShareRejectNoResponse
		}
	}
	log.Printf("[E2EE Megolm Engine] Initialized with DeviceID=%s (min_trust=%s, allow_key_sharing=%t)",
		b.BotClient.DeviceID, minTrust, b.Config.Bridge.Encryption.IsKeySharingAllowed())

	AutoTrustDevices(b.Ctx)
	if err := GenerateAndUploadCrossSigningKeys(b.Ctx); err != nil {
		log.Printf("[CrossSigning] Could not initialize bot signing keys (%T)", err)
	}
	if err := replenishBotKeys(b.Ctx, b.CryptoHelper.Machine()); err != nil {
		if b.Config.Bridge.Encryption.Require {
			return fmt.Errorf("publish bot device keys: %w", err)
		}
		log.Printf("[E2EE] Failed to publish bot device keys: %v", err)
	}
	initVerificationHelper(b.Ctx)

	startMatrixEventProcessors(b.Ctx)

	return nil
}

// Start launches background workers and the AppService HTTP server.
func (b *Bridge) Start() {
	b.UserManager.StartAll(b.Ctx)

	go startPollSyncWorker(b.Ctx)

	// Publish readiness after initialization, before HTTP handlers can read it.
	b.AS.Ready = true
	go func() {
		log.Printf("[Appservice] Starting HTTP server listening on 0.0.0.0:%d...", DefaultHttpPort)
		b.AS.Start()
	}()
}

// Stop gracefully shuts down the bridge.
func (b *Bridge) Stop() {
	log.Println("Stopping mautrix-max bridge...")
	b.Cancel()
	if b.AS != nil {
		b.AS.Stop()
	}
	if b.UserManager != nil {
		b.UserManager.StopAll()
	}
	if b.DB != nil {
		_ = b.DB.Close()
	}
	log.Println("Mautrix-max bridge stopped gracefully.")
}

// CryptoHelper.Init has already verified or created the device. Query the
// current stock before calling ShareKeys, which may resend a pending batch
// even when the server already holds enough keys.
func replenishBotKeys(ctx context.Context, machine *crypto.OlmMachine) error {
	return replenishIfLow(ctx, machine.Client, int(machine.GetAccount().Internal.MaxNumberOfOneTimeKeys()/2), machine.ShareKeys)
}

func replenishIfLow(ctx context.Context, client *mautrix.Client, target int, share func(context.Context, int) error) error {
	resp, err := client.UploadKeys(ctx, &mautrix.ReqUploadKeys{})
	if err != nil {
		return err
	}
	count := resp.OneTimeKeyCounts.SignedCurve25519
	if count >= target {
		return nil
	}
	return share(ctx, count)
}

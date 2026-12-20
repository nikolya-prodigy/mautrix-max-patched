package bridge

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v3"
)

type registrationNamespace struct {
	Exclusive bool   `yaml:"exclusive"`
	Regex     string `yaml:"regex"`
}

type registrationNamespaces struct {
	Users   []registrationNamespace `yaml:"users"`
	Rooms   []registrationNamespace `yaml:"rooms"`
	Aliases []registrationNamespace `yaml:"aliases"`
}

type registrationYAML struct {
	ID              string                 `yaml:"id"`
	URL             string                 `yaml:"url"`
	ASToken         string                 `yaml:"as_token"`
	HSToken         string                 `yaml:"hs_token"`
	SenderLocalpart string                 `yaml:"sender_localpart"`
	RateLimited     bool                   `yaml:"rate_limited"`
	SoruEphemeral   bool                   `yaml:"de.sorunome.msc2409.push_ephemeral"`
	PushEphemeral   bool                   `yaml:"push_ephemeral"`
	MSC3202         bool                   `yaml:"org.matrix.msc3202"`
	Namespaces      registrationNamespaces `yaml:"namespaces"`
}

func generateRandomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate random token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// GenerateRegistration creates a Synapse registration.yaml from config.yaml,
// replacing missing or placeholder tokens with random hex secrets and saving config.yaml.
func GenerateRegistration(cfgPath, regPath string) error {
	if cfgPath == "" {
		cfgPath = "config.yaml"
	}
	if regPath == "" {
		regPath = "registration.yaml"
	}

	configExisted := true
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		configExisted = false
		AppConfig = Config{
			Homeserver: HomeserverConfig{
				Address: DefaultHomeserverURL,
				Domain:  DefaultHomeserverDomain,
			},
			Appservice: AppserviceConfig{
				Address:     fmt.Sprintf("http://mautrix-max:%d", DefaultHttpPort),
				ID:          "max",
				BotLocal:    "maxbot",
				BotDeviceID: "MAX_BRIDGE_BOT",
			},
			Bridge: BridgeConfig{
				Database: "sqlite:/data/mautrix-max.db",
				Permissions: map[string]string{
					"@admin:example.com": "admin",
					"example.com":        "user",
					"*":                  "deny",
				},
				Encryption: EncryptionConfig{
					Allow:         true,
					Default:       false,
					MinTrustLevel: "unverified",
				},
				AvatarBadge:             true,
				PreserveDeletedMessages: true,
				MaxVideoSizeMB:          50,
			},
			MAX: MaxConfig{
				WSURL: "wss://api.oneme.ru/websocket",
			},
			Sync: SyncConfig{
				Limit:               50,
				InitialHistoryCount: 10,
			},
		}
	} else if err := LoadConfig(cfgPath); err != nil {
		return fmt.Errorf("failed to load config %s: %w", cfgPath, err)
	}

	configDirty := !configExisted

	if AppConfig.Homeserver.Domain == "" {
		AppConfig.Homeserver.Domain = DefaultHomeserverDomain
		configDirty = true
	}
	if AppConfig.Appservice.ID == "" {
		AppConfig.Appservice.ID = "max"
		configDirty = true
	}
	if AppConfig.Appservice.BotLocal == "" {
		AppConfig.Appservice.BotLocal = "maxbot"
		configDirty = true
	}
	if AppConfig.Appservice.Address == "" {
		AppConfig.Appservice.Address = fmt.Sprintf("http://mautrix-max:%d", DefaultHttpPort)
		configDirty = true
	}

	if isPlaceholderSecret(AppConfig.Appservice.ASToken) {
		tok, err := generateRandomHexToken(32)
		if err != nil {
			return err
		}
		AppConfig.Appservice.ASToken = tok
		configDirty = true
	}
	if isPlaceholderSecret(AppConfig.Appservice.HSToken) {
		tok, err := generateRandomHexToken(32)
		if err != nil {
			return err
		}
		AppConfig.Appservice.HSToken = tok
		configDirty = true
	}
	if AppConfig.Bridge.Encryption.Allow && isPlaceholderSecret(AppConfig.ResolveCryptoPassphrase()) {
		pass, err := generateRandomHexToken(32)
		if err != nil {
			return err
		}
		AppConfig.Bridge.Encryption.Passphrase = pass
		configDirty = true
	}

	if configDirty {
		if dir := filepath.Dir(cfgPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("failed to create config directory %s: %w", dir, err)
			}
		}
		if err := SaveConfig(cfgPath); err != nil {
			return fmt.Errorf("failed to save updated config %s: %w", cfgPath, err)
		}
	}

	escapedDomain := regexp.QuoteMeta(AppConfig.Homeserver.Domain)
	reg := registrationYAML{
		ID:              AppConfig.Appservice.ID,
		URL:             AppConfig.Appservice.Address,
		ASToken:         AppConfig.Appservice.ASToken,
		HSToken:         AppConfig.Appservice.HSToken,
		SenderLocalpart: AppConfig.Appservice.BotLocal,
		RateLimited:     false,
		SoruEphemeral:   true,
		PushEphemeral:   true,
		MSC3202:         true,
		Namespaces: registrationNamespaces{
			Users: []registrationNamespace{
				{
					Exclusive: true,
					Regex:     fmt.Sprintf("@max_.*:%s", escapedDomain),
				},
			},
			Rooms: []registrationNamespace{},
			Aliases: []registrationNamespace{
				{
					Exclusive: true,
					Regex:     fmt.Sprintf("#max_.*:%s", escapedDomain),
				},
			},
		},
	}

	data, err := yaml.Marshal(&reg)
	if err != nil {
		return fmt.Errorf("failed to marshal registration YAML: %w", err)
	}

	if dir := filepath.Dir(regPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create registration directory %s: %w", dir, err)
		}
	}

	if err := writePrivateYAML(regPath, data); err != nil {
		return fmt.Errorf("failed to write registration file %s: %w", regPath, err)
	}

	log.Printf("[Registration] Generated %s (config: %s, domain: %s, bot: @%s:%s)",
		regPath, cfgPath, AppConfig.Homeserver.Domain, AppConfig.Appservice.BotLocal, AppConfig.Homeserver.Domain)
	return nil
}

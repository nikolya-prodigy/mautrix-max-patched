package bridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/id"
)

func TestConfigValidateRejectsPlaceholdersAndMissingSecrets(t *testing.T) {
	t.Setenv("HOMESERVER_URL", "")
	t.Setenv("HOMESERVER_DOMAIN", "")
	t.Setenv("APPSERVICE_AS_TOKEN", "")
	t.Setenv("APPSERVICE_HS_TOKEN", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("CRYPTO_PASSPHRASE", "")

	baseValid := func() Config {
		return Config{
			Homeserver: HomeserverConfig{
				Address: "http://synapse:8008",
				Domain:  "example.com",
			},
			Appservice: AppserviceConfig{
				ASToken: "real_as_token_0123456789abcdef",
				HSToken: "real_hs_token_0123456789abcdef",
			},
			Bridge: BridgeConfig{
				Database: "sqlite:/tmp/test.db",
				Encryption: EncryptionConfig{
					Allow:      true,
					Passphrase: "strong_random_passphrase_123456",
				},
			},
		}
	}

	c := baseValid()
	if err := c.Validate(); err != nil {
		t.Fatalf("expected valid config to pass, got: %v", err)
	}

	c = baseValid()
	c.Appservice.ASToken = "max_as_token_secret_12345"
	if err := c.Validate(); err == nil {
		t.Fatalf("expected placeholder as_token to fail validation")
	}

	c = baseValid()
	c.Bridge.Encryption.Passphrase = ""
	if err := c.Validate(); err == nil {
		t.Fatalf("expected missing crypto passphrase to fail validation when encryption.allow=true")
	}

	c = baseValid()
	c.Bridge.Encryption.Allow = false
	c.Bridge.Encryption.Passphrase = ""
	if err := c.Validate(); err != nil {
		t.Fatalf("expected missing passphrase to be allowed when encryption.allow=false, got: %v", err)
	}
}

func TestGenerateRegistrationCreatesValidTokensAndYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	regPath := filepath.Join(dir, "registration.yaml")

	origCfg := AppConfig
	defer func() { AppConfig = origCfg }()

	if err := GenerateRegistration(cfgPath, regPath); err != nil {
		t.Fatalf("GenerateRegistration failed: %v", err)
	}

	for _, path := range []string{cfgPath, regPath} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0077 != 0 {
			t.Errorf("%s exposes tokens: %v", path, st.Mode())
		}
	}
	regBytes, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatalf("failed to read registration.yaml: %v", err)
	}
	var reg registrationYAML
	if err := yaml.Unmarshal(regBytes, &reg); err != nil {
		t.Fatalf("failed to unmarshal registration.yaml: %v", err)
	}

	if len(reg.ASToken) != 64 || len(reg.HSToken) != 64 {
		t.Fatalf("expected 64-char hex tokens, got as=%d hs=%d", len(reg.ASToken), len(reg.HSToken))
	}
	if !reg.SoruEphemeral || !reg.PushEphemeral || !reg.MSC3202 {
		t.Fatalf("expected MSC2409/MSC3202 flags to be true: %+v", reg)
	}
	if len(reg.Namespaces.Users) == 0 || !strings.Contains(reg.Namespaces.Users[0].Regex, "@max_.*:") {
		t.Fatalf("unexpected user namespaces: %+v", reg.Namespaces.Users)
	}

	if err := LoadConfig(cfgPath); err != nil {
		t.Fatalf("failed to load generated config.yaml: %v", err)
	}
	if AppConfig.Appservice.ASToken != reg.ASToken || AppConfig.Appservice.HSToken != reg.HSToken {
		t.Fatalf("tokens in config.yaml and registration.yaml do not match")
	}
	if err := AppConfig.Validate(); err != nil {
		t.Fatalf("generated config.yaml failed validation: %v", err)
	}
}

func TestPermissionsAndEncryptionPolicy(t *testing.T) {
	origCfg := AppConfig
	defer func() { AppConfig = origCfg }()

	AppConfig = Config{
		Homeserver: HomeserverConfig{Domain: "example.com"},
		Bridge: BridgeConfig{
			Permissions: map[string]string{
				"@admin:example.com": "admin",
				"example.com":        "user",
				"*":                  "deny",
			},
			Encryption: EncryptionConfig{
				MinTrustLevel: "cross-signed-tofu",
			},
		},
	}

	if !HasPermission("@admin:example.com", PermissionAdmin) {
		t.Fatalf("expected admin to have PermissionAdmin")
	}
	if HasPermission("@bob:example.com", PermissionAdmin) {
		t.Fatalf("expected regular user not to have PermissionAdmin")
	}
	if !HasPermission("@bob:example.com", PermissionUser) {
		t.Fatalf("expected domain user to have PermissionUser")
	}
	if HasPermission("@stranger:other.org", PermissionRelay) {
		t.Fatalf("expected stranger to be denied")
	}

	if AppConfig.Bridge.Encryption.IsKeySharingAllowed() {
		t.Fatalf("expected AllowKeySharing default to be false")
	}
	allow := true
	AppConfig.Bridge.Encryption.AllowKeySharing = &allow
	if !AppConfig.Bridge.Encryption.IsKeySharingAllowed() {
		t.Fatalf("expected AllowKeySharing=true when explicitly set")
	}
	if got := AppConfig.Bridge.Encryption.ParseMinTrustState(); got != id.TrustStateCrossSignedTOFU {
		t.Fatalf("expected TrustStateCrossSignedTOFU, got %v", got)
	}

	if got := redactSecret(""); got != "<empty>" {
		t.Fatalf("unexpected empty redact: %q", got)
	}
	if got := redactSecret("supersecret"); strings.Contains(got, "super") || !strings.Contains(got, "len=11") {
		t.Fatalf("unexpected redact output: %q", got)
	}
}

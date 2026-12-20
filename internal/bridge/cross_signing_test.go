package bridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

func TestCrossSigningBootstrapRequiresConfirmedAbsence(t *testing.T) {
	const bot id.UserID = "@maxbot:example.org"
	for _, tc := range []struct {
		name, body    string
		want, wantErr bool
	}{
		{"first launch", `{"device_keys":{}}`, true, false},
		{"restart", `{"device_keys":{},"master_keys":{"@maxbot:example.org":{}}}`, false, false},
		{"partial identity", `{"device_keys":{},"self_signing_keys":{"@maxbot:example.org":{}}}`, false, false},
		{"partial failure", `{"device_keys":{},"failures":{"example.org":{}}}`, false, true},
		{"empty response", `{}`, false, true},
		{"bad response", `invalid`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req mautrix.ReqQueryKeys
				if r.Method != http.MethodPost || r.URL.Path != "/_matrix/client/v3/keys/query" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.DeviceKeys) != 1 || req.DeviceKeys[bot] == nil {
					t.Error("expected a key query for the bot")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client, err := mautrix.NewClient(server.URL, bot, "test")
			if err != nil {
				t.Fatal(err)
			}
			got, err := canBootstrapCrossSigning(t.Context(), client)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("bootstrap = %v, error = %v", got, err)
			}
		})
	}
}

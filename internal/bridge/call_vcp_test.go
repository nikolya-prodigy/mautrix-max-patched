package bridge

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pierrec/lz4/v4"
)

func syntheticVCP(t *testing.T, data map[string]any) string {
	t.Helper()
	data["filler"] = strings.Repeat("synthetic", 60)
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	compressed := make([]byte, lz4.CompressBlockBound(len(raw)))
	n, err := new(lz4.Compressor).CompressBlock(raw, compressed)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("uncompressed fixture")
	}
	return strconv.Itoa(len(raw)) + ":" + base64.StdEncoding.EncodeToString(compressed[:n])
}

func TestVCPShape(t *testing.T) {
	full := syntheticVCP(t, map[string]any{"tkn": "fake", "wse": "wss://example.invalid/ws2", "trne": "turn:example.invalid", "stne": "stun:example.invalid"})
	got, err := inspectVCP(full)
	if err != nil {
		t.Fatal(err)
	}
	if got != (vcpShape{true, true, true, true}) {
		t.Fatal("incorrect field detection")
	}
	got, err = inspectVCP(syntheticVCP(t, map[string]any{"wse": nil, "tkn": "", "stn": "test", "tr": "test"}))
	if err != nil {
		t.Fatal(err)
	}
	if got != (vcpShape{false, false, true, true}) {
		t.Fatal("incorrect field aliases")
	}
	_, b64, _ := strings.Cut(full, ":")
	for _, bad := range []string{"", "99999999:AA==", "-1:AA==", "14:bad!", "26:AA==", "3:" + b64, full + "\n", full[:len(full)-4], "5:" + strings.Repeat("A", 100000)} {
		if _, err := inspectVCP(bad); err != errVCP {
			t.Fatal("invalid configuration accepted")
		}
	}
}

func TestCallProbePrivacy(t *testing.T) {
	raw := syntheticVCP(t, map[string]any{"tkn": "secret", "wse": "wss://example.invalid", "trne": "turn:example.invalid", "stne": "stun:example.invalid"})
	data := map[string]any{"type": "AUDIO", "chatId": int64(0), "callerId": int64(4523123), "conversationId": dmConversation, "vcp": raw}
	got := callProbeSummary(data, true, true)
	const expected = "push=137 parsed=true has_chat=true zero_chat=true fresh=true uuid=true caller=true audio=true vcp=true text=true lz4_json=true signaling=true token=true stun=true turn=true eligible=true"
	if got != expected {
		t.Fatal("unexpected telemetry")
	}
	data["vcp"] = "malformed-secret"
	if strings.Contains(callProbeSummary(data, true, true), "secret") {
		t.Fatal("sensitive value exposed")
	}
}

func TestCallProbeDeadline(t *testing.T) {
	u, _ := setupSyncPolicyTest(t, SyncConfig{ManualPortals: true})
	AppConfig.Bridge.Encryption.Require = true
	if u.callProbeEnabled() {
		t.Fatal("probe active by default")
	}
	AppConfig.MAX.CallProbeFor = string(u.MXID)
	AppConfig.MAX.ExperimentalCallDeclineFor = string(u.MXID)
	if u.callProbeEnabled() || u.callDeclineEnabled() {
		t.Fatal("missing deadline allowed")
	}
	AppConfig.MAX.CallProbeUntil = time.Now().Add(time.Minute)
	if !u.callProbeEnabled() || !u.callDeclineEnabled() {
		t.Fatal("owner not enabled")
	}
	other := &User{MXID: "@bob:example.org"}
	if other.callProbeEnabled() || other.callDeclineEnabled() {
		t.Fatal("other account enabled")
	}
	AppConfig.MAX.CallProbeUntil = time.Now().Add(-time.Second)
	if u.callProbeEnabled() || u.callDeclineEnabled() {
		t.Fatal("expired probe active")
	}
}

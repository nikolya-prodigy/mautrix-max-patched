package callaudio

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/pierrec/lz4/v4"
)

func syntheticVCP(t *testing.T, data map[string]any) string {
	t.Helper()
	data["filler"] = strings.Repeat("synthetic", 60)
	raw, err := json.Marshal(data)
	check(t, err)
	compressed := make([]byte, lz4.CompressBlockBound(len(raw)))
	n, err := new(lz4.Compressor).CompressBlock(raw, compressed)
	check(t, err)
	if n == 0 {
		t.Fatal("uncompressed fixture")
	}
	return strconv.Itoa(len(raw)) + ":" + base64.StdEncoding.EncodeToString(compressed[:n])
}

func TestVCPShape(t *testing.T) {
	full := syntheticVCP(t, map[string]any{"tkn": "fake", "wse": "wss://example.invalid/ws2", "trne": "turn:example.invalid", "stne": "stun:example.invalid"})
	got, err := inspectVCP(full)
	check(t, err)
	if got != (vcpShape{true, true, true, true}) {
		t.Fatal("incorrect field detection")
	}
	got, err = inspectVCP(syntheticVCP(t, map[string]any{"wse": nil, "tkn": "", "stn": "test", "tr": "test"}))
	check(t, err)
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

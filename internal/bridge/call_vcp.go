package bridge

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/pierrec/lz4/v4"
)

// Probe only the length:base64(LZ4 block) variant reported by maxcalls.
// No connection, credentials, addresses or original packet leave this parser.
type vcpShape struct {
	signaling, token, stun, turn bool
}

var errVCP = errors.New("unknown or malformed call configuration")

func inspectVCP(value string) (vcpShape, error) {
	var fields map[string]json.RawMessage
	if decodeVCP(value, &fields) != nil || fields == nil {
		return vcpShape{}, errVCP
	}
	has := func(key string) bool {
		b := fields[key]
		return len(b) > 2 && b[0] == '"'
	}
	return vcpShape{signaling: has("wse"), token: has("tkn"), stun: has("stne") || has("stn"),
		turn: has("trne") || has("tr")}, nil
}

func decodeVCP(value string, dst any) error {
	const limit = 64 << 10
	size, encoded, ok := strings.Cut(value, ":")
	if !ok || len(size) > 5 || len(encoded) > base64.StdEncoding.EncodedLen(lz4.CompressBlockBound(limit)) ||
		strings.ContainsAny(encoded, "\r\n") {
		return errVCP
	}
	n, err := strconv.ParseUint(size, 10, 32)
	if err != nil || n < 2 || n > limit {
		return errVCP
	}
	compressed, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return errVCP
	}
	defer clear(compressed)
	raw := make([]byte, n)
	defer clear(raw)
	got, err := lz4.UncompressBlock(compressed, raw)
	if err != nil || got != len(raw) {
		return errVCP
	}
	if json.Unmarshal(raw, dst) != nil {
		return errVCP
	}
	return nil
}

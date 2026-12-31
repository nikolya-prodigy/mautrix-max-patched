package logging

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestLogPrivacy(t *testing.T) {
	for _, format := range []string{"json", "console"} {
		t.Run(format, func(t *testing.T) {
			var buf bytes.Buffer
			out := zerolog.New(&buf)
			if format == "console" {
				out = zerolog.New(zerolog.ConsoleWriter{Out: &buf, NoColor: true})
			}
			raw := "https://private.test/_matrix?access_token=SENSITIVE @alice:example.org !room:example.org +79999999999 postgres://user:pw@db SECRET_MESSAGE"
			std := log.New(stdLogBridge{out}, "", log.Lshortfile)
			std.Printf("[Matrix ERROR] connection refused: %s", raw)
			std.Printf("[DEBUG] %s", raw)
			sdk := zerolog.New(sdkWriter{out}).With().Caller().Logger()
			sdk.Warn().Str("component", "crypto").Str("sender", raw).Int("status_code", 403).Err(errors.New("M_FORBIDDEN "+raw)).Interface("nested", map[string]string{raw: raw}).Msg(raw)
			writer := sdkWriter{out}
			_, _ = writer.Write([]byte(raw))
			got := buf.String()
			for _, s := range strings.Fields(raw) {
				if strings.Contains(got, s) {
					t.Fatal("sensitive value retained")
				}
			}
			for _, s := range []string{"SENSITIVE", "example.org", "private.test", "SECRET_MESSAGE", "postgres://", "alice"} {
				if strings.Contains(got, s) {
					t.Fatal("sensitive substring retained")
				}
			}
			for _, s := range []string{"privacy_test.go:", "connection refused", "Matrix access denied", "403", "crypto", "unrecognized SDK event"} {
				if !strings.Contains(got, s) {
					t.Errorf("missing diagnostic %q", s)
				}
			}
		})
	}
}

func TestLogLevels(t *testing.T) {
	var buf bytes.Buffer
	out := zerolog.New(&buf).Level(zerolog.WarnLevel)
	std := log.New(stdLogBridge{out}, "", log.Lshortfile)
	std.Print("[DEBUG] arbitrary")
	std.Print("ordinary activity")
	if buf.Len() != 0 {
		t.Fatal("ignored level")
	}
	std.Print("[Main] Failed to load config: private")
	if !strings.Contains(buf.String(), `"level":"error"`) || strings.Contains(buf.String(), "private") {
		t.Fatal("unsafe startup error")
	}
}

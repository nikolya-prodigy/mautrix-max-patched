package logging

import (
	"io"
	"log"
	"os"
	"strings"

	"github.com/rs/zerolog"
)

// ParseLevel converts a level name string into a zerolog.Level.
func ParseLevel(levelStr string) zerolog.Level {
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "trace":
		return zerolog.TraceLevel
	case "debug":
		return zerolog.DebugLevel
	case "warn", "warning":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	default:
		return zerolog.InfoLevel
	}
}

type stdLogBridge struct {
	logger zerolog.Logger
}

func (w stdLogBridge) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if msg == "" {
		return len(p), nil
	}
	source, body, ok := strings.Cut(msg, ": ")
	if !ok || !sourceLine.MatchString(source) {
		source, body = "", msg
	}
	upper := strings.ToUpper(body)
	level := zerolog.InfoLevel
	switch {
	case strings.Contains(upper, "[DEBUG]") || strings.Contains(upper, "[DIAGNOSTIC]") || strings.Contains(upper, "PACKET DUMP"):
		level = zerolog.DebugLevel
	case strings.Contains(upper, "FATAL") || strings.Contains(upper, "PANIC") || strings.Contains(upper, "ERROR]") || strings.HasPrefix(upper, "FAILED") || strings.HasPrefix(upper, "[MAIN] FAILED"):
		level = zerolog.ErrorLevel
	case strings.Contains(upper, "WARN") || strings.Contains(upper, "FAILED") || strings.Contains(upper, "COULD NOT"):
		level = zerolog.WarnLevel
	}
	if level >= w.logger.GetLevel() {
		safeEvent(w.logger, level, source).Msg(diagnostic(source, body))
	}
	return len(p), nil
}

// Setup initializes a unified zerolog logger and redirects the standard log package through it.
func Setup(levelStr, format string) zerolog.Logger {
	if envLvl := strings.TrimSpace(os.Getenv("LOG_LEVEL")); envLvl != "" {
		levelStr = envLvl
	} else if strings.EqualFold(strings.TrimSpace(os.Getenv("DEBUG")), "true") {
		levelStr = "debug"
	}

	lvl := ParseLevel(levelStr)
	zerolog.SetGlobalLevel(lvl)

	var out io.Writer = os.Stderr
	if !strings.EqualFold(strings.TrimSpace(format), "json") {
		out = zerolog.ConsoleWriter{
			Out:        os.Stderr,
			TimeFormat: "2006/01/02 15:04:05",
		}
	}

	logger := zerolog.New(out).Level(lvl).With().Timestamp().Logger()

	log.SetFlags(log.Lshortfile)
	log.SetOutput(stdLogBridge{logger: logger})

	return zerolog.New(sdkWriter{out: logger}).Level(lvl).With().Caller().Logger()
}

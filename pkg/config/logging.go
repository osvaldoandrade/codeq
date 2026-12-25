package config

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
)

const (
	keyLogLevel  = "logLevel"
	keyLogFormat = "logFormat"
)

// The values logLevel takes.
const (
	logLevelDebug = "debug"
	logLevelInfo  = "info"
	logLevelWarn  = "warn"
	logLevelError = "error"
)

// The values logFormat takes.
const (
	logFormatJSON = "json"
	logFormatText = "text"
)

var logLevels = map[string]slog.Level{
	logLevelDebug: slog.LevelDebug,
	logLevelInfo:  slog.LevelInfo,
	logLevelWarn:  slog.LevelWarn,
	logLevelError: slog.LevelError,
}

// Logger returns a logger that writes to w the lines at LogLevel and above,
// in LogFormat. Both are read in any case. An empty one, in a Config built
// in code, is the default: info and json.
func (c *Config) Logger(w io.Writer) *slog.Logger {
	// A level that is not in the map is the zero Level, which is info.
	options := &slog.HandlerOptions{Level: logLevels[normalizeWord(c.LogLevel)]}
	if normalizeWord(c.LogFormat) == logFormatText {
		return slog.New(slog.NewTextHandler(w, options))
	}
	return slog.New(slog.NewJSONHandler(w, options))
}

func validateLogging(c *Config) []error {
	var errs []error
	if level := normalizeWord(c.LogLevel); level != "" {
		if _, ok := logLevels[level]; !ok {
			errs = append(errs, &ValueError{Key: keyLogLevel, Problem: fmt.Sprintf("%q is not debug, info, warn or error", c.LogLevel)})
		}
	}
	switch normalizeWord(c.LogFormat) {
	case "", logFormatJSON, logFormatText:
	default:
		errs = append(errs, &ValueError{Key: keyLogFormat, Problem: fmt.Sprintf("%q is not json or text", c.LogFormat)})
	}
	return errs
}

// normalizeWord is how a setting that takes one of a few words is compared.
func normalizeWord(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

package raft

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/hashicorp/go-hclog"
)

// logger is where the group logs: Logger, or the default one of log/slog.
func (c Config) logger() *slog.Logger {
	if c.Logger == nil {
		return slog.Default()
	}
	return c.Logger
}

// raftLogger returns a logger for hashicorp/raft that hands every line to logger,
// whose level and format then count for them as well.
func raftLogger(logger *slog.Logger) hclog.Logger {
	// It writes nothing itself, so it is off, and only feeds the sink.
	l := hclog.NewInterceptLogger(&hclog.LoggerOptions{Level: hclog.Off})
	l.RegisterSink(logSink{logger})
	return l
}

type logSink struct{ logger *slog.Logger }

// Accept implements hclog.SinkAdapter.
func (s logSink) Accept(_ string, level hclog.Level, msg string, args ...any) {
	ctx := context.Background()
	// The levels of hclog are one apart and those of slog four.
	to := slog.LevelInfo + 4*slog.Level(level-hclog.Info)
	if !s.logger.Enabled(ctx, to) {
		return
	}
	attrs := make([]slog.Attr, 0, len(args)/2)
	for pair := range slices.Chunk(args, 2) {
		// The library logs every request to a peer that fails. For a peer of
		// another data format the greeting has said so once, with the reason.
		if err, ok := pair[len(pair)-1].(error); ok && errors.As(err, new(*DataFormatError)) {
			return
		}
		key := fmt.Sprint(pair[0])
		switch key {
		case slog.TimeKey, slog.LevelKey, slog.MessageKey:
			key = "raft-" + key // the line has one of its own
		}
		attrs = append(attrs, slog.Any(key, readable(pair[len(pair)-1])))
	}
	s.logger.LogAttrs(ctx, to, "raft: "+msg, attrs...)
}

// readable returns value the way it reads best in both log formats. Raft logs
// servers, its own state and texts to be formatted, of which JSON would show the
// exported fields or nothing at all.
func readable(value any) any {
	switch v := value.(type) {
	case hclog.Format:
		return fmt.Sprintf(fmt.Sprint(v[0]), v[1:]...)
	case error:
		return v.Error()
	}
	if slog.AnyValue(value).Kind() == slog.KindAny {
		return fmt.Sprintf("%+v", value)
	}
	return value
}

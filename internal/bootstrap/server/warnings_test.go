package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// A rate limit without one of its numbers limits nothing, and the log says so
// when the server starts.
func TestStartWarnsAboutARateLimitThatLimitsNothing(t *testing.T) {
	var log bytes.Buffer
	cfg := &config.Config{}
	cfg.RateLimit.Producer = config.RateLimitBucketConfig{RequestsPerMinute: 600, BurstSize: 10}
	cfg.RateLimit.Worker.RequestsPerMinute = 600
	warnAboutSettings(slog.New(slog.NewJSONHandler(&log, nil)), cfg)
	var warning struct{ Level, Event, Setting string }
	if err := json.Unmarshal(log.Bytes(), &warning); err != nil {
		t.Fatalf("the log is not one warning: %v\n%s", err, log.String())
	}
	if warning.Level != "WARN" || warning.Event != "codeq_rate_limit_incomplete" || warning.Setting != "rateLimit.worker" {
		t.Errorf("warning %+v, want one about rateLimit.worker", warning)
	}
}

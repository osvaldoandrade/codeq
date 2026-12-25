package config

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestLimitsDefaults: the documented defaults (docs/limits.md), however the
// configuration was made.
func TestLimitsDefaults(t *testing.T) {
	readyPerStream := int64(1024)
	want := LimitsConfig{
		MaxBodyBytes: 1048576, MaxDelaySeconds: 2592000, MaxLeaseSeconds: 43200, MaxCreateBatch: 100, MaxResultBatch: 100, MaxClaimBatch: 10,
		MinScheduleIntervalSeconds: 1, MaxReadyPerStream: &readyPerStream, MaxSubscriptionsPerTopic: 16,
	}
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Limits, want) {
		t.Errorf("loaded limits = %+v, want %+v", cfg.Limits, want)
	}
	if got := (LimitsConfig{}).OrDefaults(); !reflect.DeepEqual(got, want) {
		t.Errorf("limits of a Config built in code = %+v, want %+v", got, want)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("the defaults must validate: %v", err)
	}
}

func TestLimitsFromYAMLAndEnvironment(t *testing.T) {
	path := writeConfig(t, `
limits:
  maxBodyBytes: 2097152
  maxDelaySeconds: 3600
  maxLeaseSeconds: 900
  maxCreateBatch: 50
  maxClaimBatch: 32
  minScheduleIntervalSeconds: 60
  tenantMaxInFlight: 200
  maxReadyPerStream: 0
  maxQueuedPerQueue: 1000
  maxTopicsPerTenant: 8
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	// A key that is not set keeps its default. The zero of maxReadyPerStream is
	// set, and means no limit.
	unlimited := int64(0)
	if want := (LimitsConfig{
		MaxBodyBytes: 2097152, MaxDelaySeconds: 3600, MaxLeaseSeconds: 900, MaxCreateBatch: 50, MaxResultBatch: 100, MaxClaimBatch: 32,
		MinScheduleIntervalSeconds: 60, TenantMaxInFlight: 200, MaxReadyPerStream: &unlimited, MaxQueuedPerQueue: 1000, MaxTopicsPerTenant: 8,
		MaxSubscriptionsPerTopic: 16,
	}); !reflect.DeepEqual(cfg.Limits, want) {
		t.Errorf("limits = %+v, want %+v", cfg.Limits, want)
	}

	t.Setenv("LIMITS_MAX_BODY_BYTES", "4194304")
	t.Setenv("LIMITS_MAX_DELAY_SECONDS", "7200")
	t.Setenv("LIMITS_MAX_LEASE_SECONDS", "1800")
	t.Setenv("LIMITS_MAX_CREATE_BATCH", "60")
	t.Setenv("LIMITS_MAX_RESULT_BATCH", "70")
	t.Setenv("LIMITS_MAX_CLAIM_BATCH", "16")
	t.Setenv("LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS", "300")
	t.Setenv("LIMITS_TENANT_MAX_IN_FLIGHT", "400")
	t.Setenv("LIMITS_MAX_READY_PER_STREAM", "64")
	t.Setenv("LIMITS_MAX_QUEUED_PER_QUEUE", "5000000000")
	t.Setenv("LIMITS_MAX_SCHEDULES_PER_TENANT", "20")
	t.Setenv("LIMITS_MAX_TOPICS_PER_TENANT", "0")
	t.Setenv("LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC", "5")
	if cfg, err = LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	readyPerStream := int64(64)
	if want := (LimitsConfig{
		MaxBodyBytes: 4194304, MaxDelaySeconds: 7200, MaxLeaseSeconds: 1800, MaxCreateBatch: 60, MaxResultBatch: 70, MaxClaimBatch: 16,
		MinScheduleIntervalSeconds: 300, TenantMaxInFlight: 400, MaxReadyPerStream: &readyPerStream,
		MaxQueuedPerQueue: 5000000000, MaxSchedulesPerTenant: 20, MaxTopicsPerTenant: 0, MaxSubscriptionsPerTopic: 5,
	}); !reflect.DeepEqual(cfg.Limits, want) {
		t.Errorf("limits from the environment = %+v, want %+v", cfg.Limits, want)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid limits rejected: %v", err)
	}
}

func TestLimitsOutOfRangeStopTheStart(t *testing.T) {
	base := func() *Config {
		cfg, err := LoadConfigOptional("")
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for name, tc := range map[string]struct {
		change func(*Config)
		names  string
	}{
		"body too small":         {func(c *Config) { c.Limits.MaxBodyBytes = 100 }, "limits.maxBodyBytes"},
		"body too large":         {func(c *Config) { c.Limits.MaxBodyBytes = 1 << 40 }, "limits.maxBodyBytes"},
		"negative delay":         {func(c *Config) { c.Limits.MaxDelaySeconds = -1 }, "limits.maxDelaySeconds"},
		"negative lease":         {func(c *Config) { c.Limits.MaxLeaseSeconds = -1 }, "limits.maxLeaseSeconds"},
		"create batch too large": {func(c *Config) { c.Limits.MaxCreateBatch = 1 << 20 }, "limits.maxCreateBatch"},
		"negative result batch":  {func(c *Config) { c.Limits.MaxResultBatch = -5 }, "limits.maxResultBatch"},
		"negative claim batch":   {func(c *Config) { c.Limits.MaxClaimBatch = -5 }, "limits.maxClaimBatch"},
		"negative interval":      {func(c *Config) { c.Limits.MinScheduleIntervalSeconds = -1 }, "limits.minScheduleIntervalSeconds"},
		"negative tenant cap":    {func(c *Config) { c.Limits.TenantMaxInFlight = -1 }, "limits.tenantMaxInFlight"},
		"negative readys":        {func(c *Config) { n := int64(-1); c.Limits.MaxReadyPerStream = &n }, "limits.maxReadyPerStream"},
		"negative queue quota":   {func(c *Config) { c.Limits.MaxQueuedPerQueue = -1 }, "limits.maxQueuedPerQueue"},
		"negative schedules":     {func(c *Config) { c.Limits.MaxSchedulesPerTenant = -1 }, "limits.maxSchedulesPerTenant"},
		"negative topics":        {func(c *Config) { c.Limits.MaxTopicsPerTenant = -1 }, "limits.maxTopicsPerTenant"},
		"negative subscriptions": {func(c *Config) { c.Limits.MaxSubscriptionsPerTopic = -1 }, "limits.maxSubscriptionsPerTopic"},
		"too many subscriptions": {func(c *Config) { c.Limits.MaxSubscriptionsPerTopic = 101 }, "limits.maxSubscriptionsPerTopic"},
		"default lease too long": {func(c *Config) { c.DefaultLeaseSeconds = 50000 }, "defaultLeaseSeconds (50000) must be at most limits.maxLeaseSeconds (43200)"},
	} {
		cfg := base()
		tc.change(cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.names) {
			t.Errorf("%s: Validate = %v, want an error about %s", name, err, tc.names)
		}
	}

	// A malformed variable is no default: it stops the start too.
	t.Setenv("LIMITS_MAX_BODY_BYTES", "1MiB")
	_, err := LoadConfigOptional("")
	if invalid := errorsOf[*EnvError](err); len(invalid) != 1 || invalid[0].Name != "LIMITS_MAX_BODY_BYTES" {
		t.Errorf("LIMITS_MAX_BODY_BYTES=1MiB: error = %v, want one for the variable", err)
	}
}

// TestBodyLimitInRaftMode: a follower cannot forward more than 16 MiB, so a
// larger limit would not be the same on every node.
func TestBodyLimitInRaftMode(t *testing.T) {
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Raft.Enabled, cfg.Raft.SelfID, cfg.Raft.BindAddr = true, "node-1", "127.0.0.1:7000"
	cfg.Limits.MaxBodyBytes = MaxRaftBodyBytes
	if err := cfg.Validate(); err != nil {
		t.Errorf("16 MiB in Raft mode: %v", err)
	}
	cfg.Limits.MaxBodyBytes = MaxRaftBodyBytes + 1
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "limits.maxBodyBytes must be at most 16777216 when raft is enabled") {
		t.Errorf("more than 16 MiB in Raft mode: Validate = %v", err)
	}
	cfg.Raft.Enabled = false
	if err := cfg.Validate(); err != nil {
		t.Errorf("more than 16 MiB without Raft: %v", err)
	}
}

// numbersOf returns the key of every number under value, which has the key
// prefix, and the number itself.
func numbersOf(prefix string, value reflect.Value) (keys []string, numbers []int64) {
	value = reflect.Indirect(value)
	if value.Kind() != reflect.Struct {
		return []string{prefix}, []int64{value.Int()}
	}
	for i := range value.NumField() {
		k, n := numbersOf(prefix+"."+value.Type().Field(i).Tag.Get("yaml"), value.Field(i))
		keys, numbers = append(keys, k...), append(numbers, n...)
	}
	return keys, numbers
}

// variableOf returns the name of the variable of a setting: that of maxA in the
// group b is B_MAX_A.
func variableOf(key string) string {
	return strings.ToUpper(strings.ReplaceAll(regexp.MustCompile("([A-Z])").ReplaceAllString(key, "_$1"), ".", "_"))
}

// TestLimitsAreDocumented holds the tables of docs/limits.md to the settings:
// every key of the limits and of the rate limits, with its variable and its
// default.
func TestLimitsAreDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/limits.md")
	if err != nil {
		t.Fatal(err)
	}
	keys, defaults := numbersOf("limits", reflect.ValueOf(LimitsConfig{}.OrDefaults()))
	rates, off := numbersOf("rateLimit", reflect.ValueOf(RateLimitConfig{}))
	keys, defaults = append(keys, rates...), append(defaults, off...)
	var variables, refused []string
	for i, key := range keys {
		variable := variableOf(key)
		row := fmt.Sprintf("| `%s` | `%s` | `%d`", key, variable, defaults[i])
		if !strings.Contains(string(doc), row) {
			t.Errorf("docs/limits.md has no row that starts with %s", row)
		}
		// The variable of the row is the one the loader reads.
		t.Setenv(variable, "not a number")
		variables = append(variables, variable)
	}
	_, err = LoadConfigOptional("")
	for _, invalid := range errorsOf[*EnvError](err) {
		refused = append(refused, invalid.Name)
	}
	if !slices.Equal(refused, variables) {
		t.Errorf("malformed variables refused: %v, want every one: %v", refused, variables)
	}
}

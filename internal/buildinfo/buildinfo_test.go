package buildinfo

import (
	"encoding/json"
	"runtime"
	"runtime/debug"
	"testing"
)

// withToolchainInfo makes Get see settings as what `go build` embedded.
func withToolchainInfo(t *testing.T, ok bool, settings ...debug.BuildSetting) {
	t.Helper()
	original := readBuildInfo
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: settings}, ok
	}
	t.Cleanup(func() {
		readBuildInfo = original
		Stamp("", "", "")
	})
}

func TestGetReturnsWhatTheLinkerStamped(t *testing.T) {
	withToolchainInfo(t, true, debug.BuildSetting{Key: settingRevision, Value: "from-the-toolchain"})
	Stamp(" 1.2.3 ", "0123abc\n", "2026-12-25T10:00:00Z")

	want := Info{Version: "1.2.3", Commit: "0123abc", BuiltAt: "2026-12-25T10:00:00Z", GoVersion: runtime.Version()}
	if got := Get(); got != want {
		t.Fatalf("Get() = %+v, want %+v", got, want)
	}
}

func TestGetFallsBackWhenNothingWasStamped(t *testing.T) {
	tests := []struct {
		name       string
		readable   bool
		settings   []debug.BuildSetting
		wantCommit string
	}{
		{
			name:       "revision of a clean checkout",
			readable:   true,
			settings:   []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: settingRevision, Value: "60bac061"}, {Key: settingModified, Value: "false"}},
			wantCommit: "60bac061",
		},
		{
			name:       "revision of a checkout with local changes",
			readable:   true,
			settings:   []debug.BuildSetting{{Key: settingRevision, Value: "60bac061"}, {Key: settingModified, Value: "true"}},
			wantCommit: "60bac061-dirty",
		},
		{
			name:       "built outside a checkout",
			readable:   true,
			settings:   []debug.BuildSetting{{Key: "GOOS", Value: "linux"}},
			wantCommit: Unknown,
		},
		{
			name:       "no build information",
			readable:   false,
			wantCommit: Unknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withToolchainInfo(t, tt.readable, tt.settings...)
			Stamp("", "", "")

			want := Info{Version: DevVersion, Commit: tt.wantCommit, BuiltAt: Unknown, GoVersion: runtime.Version()}
			if got := Get(); got != want {
				t.Fatalf("Get() = %+v, want %+v", got, want)
			}
		})
	}
}

// A partial stamp is what the release workflow gives the CLI: a version and a
// commit, no build time.
func TestGetFillsOnlyTheMissingValues(t *testing.T) {
	withToolchainInfo(t, true, debug.BuildSetting{Key: settingRevision, Value: "from-the-toolchain"})
	Stamp("0.6.0", "", "")

	got := Get()
	if got.Version != "0.6.0" || got.Commit != "from-the-toolchain" || got.BuiltAt != Unknown {
		t.Fatalf("Get() = %+v", got)
	}
}

func TestInfoIsTheVersionEndpointBody(t *testing.T) {
	t.Parallel()
	info := Info{Version: "1.2.3", Commit: "0123abc", BuiltAt: "2026-12-25T10:00:00Z", GoVersion: "go1.26.12"}

	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	const wantJSON = `{"version":"1.2.3","commit":"0123abc","builtAt":"2026-12-25T10:00:00Z","goVersion":"go1.26.12"}`
	if string(raw) != wantJSON {
		t.Fatalf("JSON = %s, want %s", raw, wantJSON)
	}
	const wantLine = "1.2.3 (commit 0123abc, built 2026-12-25T10:00:00Z, go1.26.12)"
	if got := info.String(); got != wantLine {
		t.Fatalf("String() = %q, want %q", got, wantLine)
	}
}

// The real toolchain information must be readable without panicking,
// whatever a test binary carries.
func TestGetReadsTheRealToolchainInfo(t *testing.T) {
	Stamp("", "", "")
	got := Get()
	if got.Version != DevVersion || got.Commit == "" || got.BuiltAt != Unknown || got.GoVersion != runtime.Version() {
		t.Fatalf("Get() = %+v", got)
	}
}

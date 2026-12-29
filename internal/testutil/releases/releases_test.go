package releases

import (
	"os"
	"os/exec"
	"testing"
)

// TestBefore goes through the commits of two releases, and of a fix for the first one.
func TestBefore(t *testing.T) {
	// The settings of this machine stay out of it.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		command.Dir = dir
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	if got, err := Before(dir); err == nil {
		t.Errorf("without a repository: %q", got)
	}
	git("init", "--quiet")
	for _, commit := range []struct {
		tags []string
		want string
	}{
		{tags: []string{"v0.1.0"}, want: ""},
		{want: "v0.1.0"},
		{tags: []string{"v0.2.0-rc.1"}, want: "v0.1.0"},
		{tags: []string{"v0.2.0-rc.2", "v0.2.0"}, want: "v0.1.0"},
		{want: "v0.2.0"},
		{tags: []string{"v0.1.1"}, want: "v0.2.0"},
		{want: "v0.2.0"},
	} {
		git("commit", "--quiet", "--allow-empty", "--message", "a change")
		for _, tag := range commit.tags {
			git("tag", tag)
		}
		got, err := Before(dir)
		if got != commit.want || (err == nil) != (commit.want != "") {
			t.Errorf("on the commit with the tags %q: %q, %v; want %q", commit.tags, got, err, commit.want)
		}
	}
}

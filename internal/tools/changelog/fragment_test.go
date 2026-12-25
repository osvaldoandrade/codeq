package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckAcceptsEveryCategory(t *testing.T) {
	t.Parallel()
	fragments := map[string]string{
		"security-1-constant-time.md": "- Tokens are compared in constant time.\n",
		"breaking-2-attempts.md":      "- attempts counts deliveries.\n  Halve a doubled maxAttempts.\n",
		"added-3-defer.md":            "- defer gives a task back.\n\n- A second bullet, after a blank line.\n",
		"changed-4-wake.md":           "- A waiting claim wakes when a task arrives.\n  - A nested bullet.\n",
		"deprecated-5-subs.md":        "- Queue-ready subscriptions are deprecated.\n",
		"removed-6-cluster.md":        "- The static-ring cluster mode is gone.\n",
		"fixed-7-heartbeat.md":        "\n\n- Heartbeat on an unknown task answers 404.\n\n",
		"upcoming-8-durable.md":       "- Raft will sync to disk by default.\n",
		"added-9-saved-with-crlf.md":  "- Saved on Windows,\r\n  with a continuation.\r\n",
		"added-10-0-digits-2-slug.md": "- Digits and dashes are fine in a slug.   \n",
		"added-12-links.md":           "- See [the\n  guide](https://example.com/guide#a), or `tasks[](docs)` in code.\n",
		// Neither is a fragment: the README describes the convention, and
		// hidden files are left behind by editors and file managers.
		".DS_Store":              "\x00\x01",
		".added-11-draft.md.swp": "not a bullet",
	}
	dir := newRepo(t, fragments)

	got := changelog(t, dir, commandCheck)
	if got.status != exitOK || got.stderr != "" {
		t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
	}
	if want := "changelog.d: 11 fragments ok\n"; got.stdout != want {
		t.Errorf("stdout %q, want %q", got.stdout, want)
	}
}

func TestCheckWithoutFragmentsPasses(t *testing.T) {
	t.Parallel()
	got := changelog(t, newRepo(t, nil), commandCheck)
	if got.status != exitOK || got.stdout != "changelog.d: 0 fragments ok\n" {
		t.Fatalf("status %d, stdout %q, stderr %q", got.status, got.stdout, got.stderr)
	}
}

func TestCheckNamesEveryBadFile(t *testing.T) {
	t.Parallel()
	const (
		badName = "the name is not <category>-<issue>-<slug>.md"
		empty   = "is empty"
	)
	bad := map[string]struct {
		content string
		reason  string
	}{
		"feature-12-thing.md":               {content: "- A thing.\n", reason: badName},
		"added-thing.md":                    {content: "- A thing.\n", reason: badName},
		"added-12.md":                       {content: "- A thing.\n", reason: badName},
		"added-12-.md":                      {content: "- A thing.\n", reason: badName},
		"added-12-New-Thing.md":             {content: "- A thing.\n", reason: badName},
		"added-12-new_thing.md":             {content: "- A thing.\n", reason: badName},
		"added-12-thing.txt":                {content: "- A thing.\n", reason: badName},
		"Added-12-thing.md":                 {content: "- A thing.\n", reason: badName},
		"added-99999999999999999999-big.md": {content: "- A thing.\n", reason: "the issue number is out of range"},
		"added-13-empty.md":                 {content: "", reason: empty},
		"added-14-blank.md":                 {content: "\n  \n\t\n", reason: empty},
		"added-15-prose.md":                 {content: "A sentence.\n", reason: `line 1 does not start a bullet with "- "`},
		"added-16-heading.md":               {content: "\n### Added\n\n- A thing.\n", reason: `line 2 does not start a bullet with "- "`},
		"added-17-continuation.md":          {content: "  A continuation of nothing.\n", reason: `line 1 does not start a bullet with "- "`},
		"added-18-empty-bullet.md":          {content: "- \n", reason: `line 1 does not start a bullet with "- "`},
		"added-19-star.md":                  {content: "* A thing.\n", reason: `line 1 does not start a bullet with "- "`},
		"added-20-tab.md":                   {content: "- A thing,\n\tcontinued with a tab.\n", reason: "line 2 is neither a bullet"},
		"added-21-one-space.md":             {content: "- A thing,\n continued with one space.\n", reason: "line 2 is neither a bullet"},
		"added-22-prose-after.md":           {content: "- A thing.\n\nA paragraph.\n", reason: "line 3 is neither a bullet"},
		"added-23-heading-after.md":         {content: "- A thing.\n## More\n- Another.\n", reason: "line 2 is neither a bullet"},
		"added-26-link.md": {
			content: "- A thing, see\n  [the guide](docs/guide.md#a-thing) and\n  [another](https://example.com/x).\n",
			reason:  `line 2 links to "docs/guide.md#a-thing": write the whole URL`,
		},
		// A hidden markdown file is checked like any other: skipped, it would
		// never be released.
		".fixed-25-hidden.md": {content: "- A thing.\n", reason: badName},
	}
	fragments := map[string]string{"fixed-30-fine.md": "- This one is fine.\n"}
	for name, f := range bad {
		fragments[name] = f.content
	}
	dir := newRepo(t, fragments)
	if err := os.Mkdir(filepath.Join(dir, fragmentsDir, "added-24-directory.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := changelog(t, dir, commandCheck)
	if got.status != exitFailed || got.stdout != "" {
		t.Fatalf("status %d, stdout %q; want status %d and nothing on stdout", got.status, got.stdout, exitFailed)
	}
	lines := strings.Split(strings.TrimSuffix(got.stderr, "\n"), "\n")
	if len(lines) != len(bad)+1 {
		t.Errorf("want one message for each of the %d bad files, got %d:\n%s", len(bad)+1, len(lines), got.stderr)
	}
	for name, f := range bad {
		if want := "changelog: changelog.d/" + name + ": " + f.reason; !strings.Contains(got.stderr, want) {
			t.Errorf("no message %q in:\n%s", want, got.stderr)
		}
	}
	if want := "changelog: changelog.d/added-24-directory.md: is not a regular file"; !strings.Contains(got.stderr, want) {
		t.Errorf("no message %q in:\n%s", want, got.stderr)
	}
	if strings.Contains(got.stderr, "fixed-30-fine.md") {
		t.Errorf("the valid fragment is reported:\n%s", got.stderr)
	}
}

// The name pattern is built from the list of categories; this is the pattern
// the convention documents.
func TestFragmentNamePattern(t *testing.T) {
	t.Parallel()
	want := `^(security|breaking|added|changed|deprecated|removed|fixed|upcoming)-([0-9]+)-[a-z0-9-]+\.md$`
	if got := fragmentName.String(); got != want {
		t.Fatalf("fragment name pattern\n got %s\nwant %s", got, want)
	}
}

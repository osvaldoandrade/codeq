package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestReleaseThenNotes follows two releases from fragments to the text the
// release workflow publishes: release writes the sections, notes reads them
// back, and each release only ever shows its own.
func TestReleaseThenNotes(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{
		"upcoming-740-attempts.md": "- From the next release attempts counts deliveries:\n" +
			"  nack and lease expiry no longer add to it.\n",
		"upcoming-771-cluster.md": "- The next release removes the static-ring cluster mode.\n" +
			"  Move to Raft before upgrading.\n" +
			"- It also removes these keys:\n" +
			"  - redisAddr\n" +
			"  - redisPassword\n",
		"added-759-changelog.md": "- Every release has a changelog section.\n",
	})

	first := changelog(t, dir, commandRelease, "0.5.16", "--date", "2026-12-26")
	if first.status != exitOK || first.stderr != "" {
		t.Fatalf("release 0.5.16: status %d, stderr:\n%s", first.status, first.stderr)
	}
	if want := "CHANGELOG.md and UPGRADING.md: added the section of 0.5.16 (2026-12-26) from 3 fragments, now deleted\n" +
		"helm/codeq/Chart.yaml: the chart installs 0.5.16\n"; first.stdout != want {
		t.Errorf("release 0.5.16 printed %q, want %q", first.stdout, want)
	}
	const firstChangelog = `## [0.5.16] - 2026-12-26

### Added

- Every release has a changelog section.

### Announced for the next release

- From the next release attempts counts deliveries:
  nack and lease expiry no longer add to it.
- The next release removes the static-ring cluster mode.
  Move to Raft before upgrading.
- It also removes these keys:
  - redisAddr
  - redisPassword
`
	const firstUpgrading = `## 0.5.16

No incompatible changes.

### What the next release will change

- From the next release attempts counts deliveries:
  nack and lease expiry no longer add to it.
- The next release removes the static-ring cluster mode.
  Move to Raft before upgrading.
- It also removes these keys:
  - redisAddr
  - redisPassword
`
	requireFile(t, dir, changelogFile, changelogIntro+"\n"+firstChangelog)
	requireFile(t, dir, upgradingFile, upgradingIntro+"\n"+firstUpgrading)
	requireFile(t, dir, chartFile, strings.ReplaceAll(chartText, "0.1.0", "0.5.16"))
	if left := fragmentFiles(t, dir); !slices.Equal(left, []string{fragmentsReadme}) {
		t.Errorf("changelog.d after the release holds %v, want only the README", left)
	}
	requireFile(t, dir, fragmentsDir+"/"+fragmentsReadme, readmeText)

	// The body of the GitHub release: the section without its heading, each
	// wrapped bullet on one line.
	const firstNotes = `### Added

- Every release has a changelog section.

### Announced for the next release

- From the next release attempts counts deliveries: nack and lease expiry no longer add to it.
- The next release removes the static-ring cluster mode. Move to Raft before upgrading.
- It also removes these keys:
  - redisAddr
  - redisPassword
`
	requireNotes(t, dir, "0.5.16", firstNotes)

	// The next release has every category. Issues sort as numbers, 9 before 761.
	addFragments(t, dir, map[string]string{
		"fixed-736-heartbeat.md":    "- Heartbeat on an unknown task answers 404.\n",
		"removed-771-cluster.md":    "- The static-ring cluster mode is gone.\n",
		"deprecated-792-subs.md":    "- Queue-ready subscriptions are deprecated.\n",
		"changed-764-wake.md":       "- A waiting claim wakes when a task arrives.\n",
		"added-761-defer.md":        "- defer gives a task back\n  without counting the delivery.\n",
		"added-9-version.md":        "- codeq version prints the build.\n",
		"breaking-771-cluster.md":   "- A server configured with cluster.enabled refuses to start.\n",
		"breaking-740-attempts.md":  "- attempts counts deliveries.\n  Halve a doubled maxAttempts.\n",
		"security-801-compare.md":   "- Tokens are compared in constant time.\n",
		"upcoming-787-durable.md":   "- The next release syncs Raft to disk by default.\n",
		"added-761-a-first-slug.md": "- Two fragments of one issue sort by name.\n",
	})
	second := changelog(t, dir, commandRelease, "v0.6.0", "--date", "2027-01-15")
	if second.status != exitOK || second.stderr != "" {
		t.Fatalf("release 0.6.0: status %d, stderr:\n%s", second.status, second.stderr)
	}
	const secondChangelog = `## [0.6.0] - 2027-01-15

### Security

- Tokens are compared in constant time.

### Breaking changes

- attempts counts deliveries.
  Halve a doubled maxAttempts.
- A server configured with cluster.enabled refuses to start.

### Added

- codeq version prints the build.
- Two fragments of one issue sort by name.
- defer gives a task back
  without counting the delivery.

### Changed

- A waiting claim wakes when a task arrives.

### Deprecated

- Queue-ready subscriptions are deprecated.

### Removed

- The static-ring cluster mode is gone.

### Fixed

- Heartbeat on an unknown task answers 404.

### Announced for the next release

- The next release syncs Raft to disk by default.
`
	const secondUpgrading = `## 0.6.0

### What breaks in this release

- attempts counts deliveries.
  Halve a doubled maxAttempts.
- A server configured with cluster.enabled refuses to start.
- The static-ring cluster mode is gone.

### What the next release will change

- The next release syncs Raft to disk by default.
`
	// CHANGELOG.md has the newest release first; UPGRADING.md is read in the
	// order of the upgrade, so its newest section is last.
	requireFile(t, dir, changelogFile, changelogIntro+"\n"+secondChangelog+"\n"+firstChangelog)
	requireFile(t, dir, upgradingFile, upgradingIntro+"\n"+firstUpgrading+"\n"+secondUpgrading)
	requireFile(t, dir, chartFile, strings.ReplaceAll(chartText, "0.1.0", "0.6.0"))
	if left := fragmentFiles(t, dir); !slices.Equal(left, []string{fragmentsReadme}) {
		t.Errorf("changelog.d after the second release holds %v, want only the README", left)
	}

	const secondNotes = `### Security

- Tokens are compared in constant time.

### Breaking changes

- attempts counts deliveries. Halve a doubled maxAttempts.
- A server configured with cluster.enabled refuses to start.

### Added

- codeq version prints the build.
- Two fragments of one issue sort by name.
- defer gives a task back without counting the delivery.

### Changed

- A waiting claim wakes when a task arrives.

### Deprecated

- Queue-ready subscriptions are deprecated.

### Removed

- The static-ring cluster mode is gone.

### Fixed

- Heartbeat on an unknown task answers 404.

### Announced for the next release

- The next release syncs Raft to disk by default.
`
	requireNotes(t, dir, "0.6.0", secondNotes)
	requireNotes(t, dir, "v0.6.0", secondNotes)
	requireNotes(t, dir, "0.5.16", firstNotes)
}

func requireFile(t *testing.T, dir, name, want string) {
	t.Helper()
	if got := readFile(t, dir, name); got != want {
		t.Errorf("%s:\n--- got\n%s--- want\n%s", name, got, want)
	}
}

func requireNotes(t *testing.T, dir, version, want string) {
	t.Helper()
	got := changelog(t, dir, commandNotes, version)
	if got.status != exitOK || got.stderr != "" {
		t.Fatalf("notes %s: status %d, stderr:\n%s", version, got.status, got.stderr)
	}
	if got.stdout != want {
		t.Errorf("notes %s:\n--- got\n%s--- want\n%s", version, got.stdout, want)
	}
}

func TestReleaseSaysWhenNothingIsIncompatible(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"fixed-736-heartbeat.md": "- Heartbeat on an unknown task answers 404.\n"})
	if got := changelog(t, dir, commandRelease, "0.5.17", "--date", "2027-01-02"); got.status != exitOK {
		t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
	}
	requireFile(t, dir, upgradingFile, upgradingIntro+"\n## 0.5.17\n\nNo incompatible changes.\n")
	requireFile(t, dir, changelogFile, changelogIntro+"\n## [0.5.17] - 2027-01-02\n\n### Fixed\n\n- Heartbeat on an unknown task answers 404.\n")
}

// What is gone breaks whoever still uses it.
func TestReleaseWithBreakingChangesOnly(t *testing.T) {
	t.Parallel()
	for _, category := range []string{categoryBreaking, categoryRemoved} {
		dir := newRepo(t, map[string]string{category + "-740-attempts.md": "- attempts counts deliveries.\n"})
		if got := changelog(t, dir, commandRelease, "0.6.0", "--date", "2027-01-15"); got.status != exitOK {
			t.Fatalf("%s: status %d, stderr:\n%s", category, got.status, got.stderr)
		}
		requireFile(t, dir, upgradingFile, upgradingIntro+"\n## 0.6.0\n\n### What breaks in this release\n\n- attempts counts deliveries.\n")
	}
}

func TestReleaseIsDatedTodayByDefault(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"added-1-thing.md": "- A thing.\n"})
	got := changelog(t, dir, commandRelease, "1.2.3")
	if got.status != exitOK {
		t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
	}
	if want := "CHANGELOG.md and UPGRADING.md: added the section of 1.2.3 (2026-12-26) from 1 fragment, now deleted\n" +
		"helm/codeq/Chart.yaml: the chart installs 1.2.3\n"; got.stdout != want {
		t.Errorf("release printed %q, want %q", got.stdout, want)
	}
	if got := readFile(t, dir, changelogFile); !strings.Contains(got, "\n## [1.2.3] - 2026-12-26\n") {
		t.Errorf("the section is not dated %s:\n%s", today.Format(dateLayout), got)
	}
}

// Flags are read wherever they are written, before or after the version.
func TestReleaseReadsFlagsBeforeTheVersion(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"added-1-thing.md": "- A thing.\n"})
	var stdout, stderr strings.Builder
	status := run([]string{commandRelease, "--dir", dir, "--date=2027-03-04", "1.2.3"}, &stdout, &stderr, nil)
	if status != exitOK {
		t.Fatalf("status %d, stderr:\n%s", status, stderr.String())
	}
	if got := readFile(t, dir, changelogFile); !strings.Contains(got, "\n## [1.2.3] - 2027-03-04\n") {
		t.Errorf("the section is not dated 2027-03-04:\n%s", got)
	}
}

// A release candidate has its own section; the final release is another one.
func TestReleaseCandidate(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"added-1-thing.md": "- A thing.\n"})
	if got := changelog(t, dir, commandRelease, "v1.0.0-rc.1", "--date", "2027-06-01"); got.status != exitOK {
		t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
	}
	requireFile(t, dir, changelogFile, changelogIntro+"\n## [1.0.0-rc.1] - 2027-06-01\n\n### Added\n\n- A thing.\n")
	requireFile(t, dir, upgradingFile, upgradingIntro+"\n## 1.0.0-rc.1\n\nNo incompatible changes.\n")
	requireNotes(t, dir, "v1.0.0-rc.1", "### Added\n\n- A thing.\n")
	if got := changelog(t, dir, commandNotes, "1.0.0"); got.status != exitFailed {
		t.Errorf("notes 1.0.0 found the section of the release candidate: status %d, stdout %q", got.status, got.stdout)
	}
}

func TestReleaseRefusedChangesNothing(t *testing.T) {
	t.Parallel()
	valid := map[string]string{
		"added-1-thing.md":       "- A thing.\n",
		"upcoming-2-removal.md":  "- The next release removes a thing.\n",
		"breaking-3-renaming.md": "- A thing has a new name.\n",
	}
	cases := map[string]struct {
		fragments map[string]string
		prepare   func(t *testing.T, dir string)
		stderr    string
	}{
		"no fragments": {
			stderr: "changelog: changelog.d has no fragments: there is nothing to release\n",
		},
		"a fragment is not a list of bullets": {
			fragments: map[string]string{"added-1-thing.md": "- A thing.\n", "fixed-2-prose.md": "A sentence.\n"},
			stderr:    "changelog: changelog.d/fixed-2-prose.md: line 1 does not start a bullet with \"- \"\n",
		},
		"a file is not named as a fragment": {
			fragments: map[string]string{"added-1-thing.md": "- A thing.\n", "notes.md": "- A note.\n"},
			stderr:    "changelog: changelog.d/notes.md: the name is not <category>-<issue>-<slug>.md",
		},
		"CHANGELOG.md is missing": {
			fragments: valid,
			prepare:   func(t *testing.T, dir string) { t.Helper(); removeFile(t, dir, changelogFile) },
			stderr:    "is --dir the repository root?",
		},
		"UPGRADING.md is missing": {
			fragments: valid,
			prepare:   func(t *testing.T, dir string) { t.Helper(); removeFile(t, dir, upgradingFile) },
			stderr:    "is --dir the repository root?",
		},
		"the chart is missing": {
			fragments: valid,
			prepare:   func(t *testing.T, dir string) { t.Helper(); removeFile(t, dir, chartFile) },
			stderr:    "is --dir the repository root?",
		},
		"the chart does not name its release": {
			fragments: valid,
			prepare: func(t *testing.T, dir string) {
				t.Helper()
				writeFile(t, dir, chartFile, strings.ReplaceAll(chartText, "appVersion:", "# appVersion:"))
			},
			stderr: "changelog: helm/codeq/Chart.yaml has no line that begins with \"appVersion:\"\n",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, tc.fragments)
			if tc.prepare != nil {
				tc.prepare(t, dir)
			}
			got := changelog(t, dir, commandRelease, "0.5.16")
			if got.status != exitFailed || got.stdout != "" {
				t.Fatalf("status %d, stdout %q; want status %d and nothing on stdout", got.status, got.stdout, exitFailed)
			}
			if !strings.Contains(got.stderr, tc.stderr) {
				t.Errorf("stderr %q does not contain %q", got.stderr, tc.stderr)
			}
			for _, doc := range []string{changelogFile, upgradingFile, chartFile} {
				if _, err := os.Stat(filepath.Join(dir, doc)); err != nil {
					continue // the case removed it
				}
				if text := readFile(t, dir, doc); strings.Contains(text, "0.5.16") {
					t.Errorf("%s was written by a refused release:\n%s", doc, text)
				}
			}
			for file, content := range tc.fragments {
				requireFile(t, dir, fragmentsDir+"/"+file, content)
			}
		})
	}
}

func removeFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// Releasing a version twice would leave two sections with one heading, and
// notes would publish the first one only.
func TestReleaseRefusesAVersionThatHasASection(t *testing.T) {
	t.Parallel()
	fragments := map[string]string{"added-1-thing.md": "- A thing.\n"}
	late := map[string]string{"fixed-2-late.md": "- A late fix.\n"}

	t.Run("in both documents", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t, fragments)
		if got := changelog(t, dir, commandRelease, "0.5.16", "--date", "2026-12-26"); got.status != exitOK {
			t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
		}
		released := readFile(t, dir, changelogFile)
		addFragments(t, dir, late)

		got := changelog(t, dir, commandRelease, "v0.5.16")
		if want := "changelog: CHANGELOG.md already has a section for 0.5.16\n"; got.status != exitFailed || got.stderr != want {
			t.Fatalf("status %d, stderr %q; want status %d and %q", got.status, got.stderr, exitFailed, want)
		}
		requireFile(t, dir, changelogFile, released)
		requireFile(t, dir, fragmentsDir+"/fixed-2-late.md", late["fixed-2-late.md"])
	})

	t.Run("in UPGRADING.md only", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t, fragments)
		writeFile(t, dir, upgradingFile, upgradingIntro+"\n## 0.5.16  \n\nWritten by hand.\n")

		got := changelog(t, dir, commandRelease, "0.5.16")
		if want := "changelog: UPGRADING.md already has a section for 0.5.16\n"; got.status != exitFailed || got.stderr != want {
			t.Fatalf("status %d, stderr %q; want status %d and %q", got.status, got.stderr, exitFailed, want)
		}
		requireFile(t, dir, changelogFile, changelogIntro)
		requireFile(t, dir, fragmentsDir+"/added-1-thing.md", fragments["added-1-thing.md"])
	})

	t.Run("another version that starts the same", func(t *testing.T) {
		t.Parallel()
		dir := newRepo(t, fragments)
		if got := changelog(t, dir, commandRelease, "0.5.16", "--date", "2026-12-26"); got.status != exitOK {
			t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
		}
		addFragments(t, dir, late)
		if got := changelog(t, dir, commandRelease, "0.5.1", "--date", "2026-12-27"); got.status != exitOK {
			t.Fatalf("0.5.1 was taken for 0.5.16: status %d, stderr:\n%s", got.status, got.stderr)
		}
		requireNotes(t, dir, "0.5.1", "### Fixed\n\n- A late fix.\n")
		requireNotes(t, dir, "0.5.16", "### Added\n\n- A thing.\n")
	})
}

// A release that cannot write one of its documents changes none of them and
// keeps the fragments, so it can be run again. All are opened before any is
// changed: a later one being read-only must not leave the first with a section
// that the next run would refuse.
func TestReleaseChangesNothingWhenADocumentIsReadOnly(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only files")
	}
	fragments := map[string]string{
		"added-1-thing.md":      "- A thing.\n",
		"upcoming-2-removal.md": "- The next release removes a thing.\n",
	}
	for _, readOnly := range []string{changelogFile, upgradingFile, chartFile} {
		t.Run(readOnly, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, fragments)
			if err := os.Chmod(filepath.Join(dir, readOnly), 0o400); err != nil {
				t.Fatal(err)
			}
			got := changelog(t, dir, commandRelease, "0.5.16")
			if got.status != exitFailed || !strings.Contains(got.stderr, readOnly) {
				t.Fatalf("status %d, stderr %q; want status %d and a message that names %s", got.status, got.stderr, exitFailed, readOnly)
			}
			if strings.Contains(got.stderr, "half written") {
				t.Errorf("nothing was written, yet the message says the release is half written:\n%s", got.stderr)
			}
			requireUnchanged(t, dir, fragments)
		})
	}
}

// A failure after the documents are written cannot be undone by the command,
// so it says what is left behind and how to get back.
func TestReleaseSaysWhenItIsHalfWritten(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root deletes from read-only directories")
	}
	fragments := map[string]string{"added-1-thing.md": "- A thing.\n"}
	dir := newRepo(t, fragments)
	fragmentsPath := filepath.Join(dir, fragmentsDir)
	if err := os.Chmod(fragmentsPath, 0o555); err != nil {
		t.Fatal(err)
	}
	// The directory must be writable again before the test removes it.
	t.Cleanup(func() { _ = os.Chmod(fragmentsPath, 0o755) })

	got := changelog(t, dir, commandRelease, "0.5.16", "--date", "2026-12-26")
	if got.status != exitFailed || got.stdout != "" {
		t.Fatalf("status %d, stdout %q; want status %d and nothing on stdout", got.status, got.stdout, exitFailed)
	}
	lines := strings.Split(strings.TrimSuffix(got.stderr, "\n"), "\n")
	hint := "changelog: the release is half written: restore CHANGELOG.md, UPGRADING.md, helm/codeq/Chart.yaml and changelog.d from git, fix the cause and run it again"
	if len(lines) != 2 || !strings.Contains(lines[0], "added-1-thing.md") || lines[1] != hint {
		t.Errorf("want the cause, then how to get back; got:\n%s", got.stderr)
	}
	if text := readFile(t, dir, changelogFile); !strings.Contains(text, "## [0.5.16] - 2026-12-26") {
		t.Errorf("the scenario needs %s written before the failure:\n%s", changelogFile, text)
	}
	requireFile(t, dir, fragmentsDir+"/added-1-thing.md", fragments["added-1-thing.md"])
}

// The documents keep what was written by hand around the sections: the
// introduction above them and the older sections as they are.
func TestReleaseKeepsTheRestOfTheDocuments(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"added-1-thing.md": "- A thing.\n"})
	const older = "## [0.5.15] - 2026-12-18\n\n### Fixed\n\n- Written by hand,  \n  with a hard line break.\n"
	writeFile(t, dir, changelogFile, changelogIntro+"\n\n\n"+older+"\n\n")
	writeFile(t, dir, upgradingFile, strings.ReplaceAll(upgradingIntro, "\n", "\r\n"))

	if got := changelog(t, dir, commandRelease, "0.5.16", "--date", "2026-12-26"); got.status != exitOK {
		t.Fatalf("status %d, stderr:\n%s", got.status, got.stderr)
	}
	requireFile(t, dir, changelogFile, changelogIntro+"\n## [0.5.16] - 2026-12-26\n\n### Added\n\n- A thing.\n\n"+older)
	requireFile(t, dir, upgradingFile, upgradingIntro+"\n## 0.5.16\n\nNo incompatible changes.\n")
}

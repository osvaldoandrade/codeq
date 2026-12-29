package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What a repository holds before its first release.
const (
	changelogIntro = "# Changelog\n\nWhat changed in each release.\n"
	upgradingIntro = "# Upgrading\n\nOne section per release.\n"
	readmeText     = "# Changelog fragments\n\nThe convention, in free text.\n"
)

// today is the day the tests run on.
var today = time.Date(2026, 12, 26, 15, 4, 5, 0, time.UTC)

// result is what one run of the command left behind.
type result struct {
	status int
	stdout string
	stderr string
}

// changelog runs the command on the repository at dir. The flag goes last,
// after the version, as "make changelog-release" users would type it.
func changelog(t *testing.T, dir string, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	status := run(slices.Concat(args, []string{"--dir", dir}), &stdout, &stderr, func() time.Time { return today })
	return result{status: status, stdout: stdout.String(), stderr: stderr.String()}
}

// chartText is the metadata of a chart, with the version of an older release.
const chartText = `apiVersion: v2
name: codeq
# The release that this chart is for.
version: "0.1.0"
appVersion: "0.1.0"
kubeVersion: ">=1.23.0-0"
`

// newRepo returns a directory with the two documents, the metadata of the chart,
// the README of changelog.d and the given fragments, keyed by file name.
func newRepo(t *testing.T, fragments map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{fragmentsDir, filepath.Dir(filepath.FromSlash(chartFile))} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, changelogFile, changelogIntro)
	writeFile(t, dir, upgradingFile, upgradingIntro)
	writeFile(t, dir, chartFile, chartText)
	writeFile(t, dir, fragmentsDir+"/"+fragmentsReadme, readmeText)
	addFragments(t, dir, fragments)
	return dir
}

func addFragments(t *testing.T, dir string, fragments map[string]string) {
	t.Helper()
	for name, content := range fragments {
		writeFile(t, dir, fragmentsDir+"/"+name, content)
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fragmentFiles lists changelog.d.
func fragmentFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, fragmentsDir))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// requireUnchanged fails when a refused command touched the documents or
// consumed a fragment.
func requireUnchanged(t *testing.T, dir string, fragments map[string]string) {
	t.Helper()
	if got := readFile(t, dir, changelogFile); got != changelogIntro {
		t.Errorf("%s changed:\n%s", changelogFile, got)
	}
	if got := readFile(t, dir, upgradingFile); got != upgradingIntro {
		t.Errorf("%s changed:\n%s", upgradingFile, got)
	}
	if got := readFile(t, dir, chartFile); got != chartText {
		t.Errorf("%s changed:\n%s", chartFile, got)
	}
	for name, content := range fragments {
		if got := readFile(t, dir, fragmentsDir+"/"+name); got != content {
			t.Errorf("fragment %s changed:\n%s", name, got)
		}
	}
}

func TestRunRejectsAWrongCommandLine(t *testing.T) {
	t.Parallel()
	fragments := map[string]string{"added-1-thing.md": "- A thing.\n"}
	cases := map[string][]string{
		"unknown command":          {"publish"},
		"check with an argument":   {commandCheck, "0.5.16"},
		"check with a date":        {commandCheck, "--date", "2026-12-26"},
		"check with a report":      {commandCheck, "--report", "report.json"},
		"api without version":      {commandAPI, "--report", "report.json"},
		"api without a report":     {commandAPI, "0.5.16"},
		"api with an empty report": {commandAPI, "0.5.16", "--report="},
		"release without version":  {commandRelease},
		"release with two":         {commandRelease, "0.5.16", "0.5.17"},
		"release of a short one":   {commandRelease, "0.5"},
		"release of a beta":        {commandRelease, "0.6.0-beta.1"},
		"release of a word":        {commandRelease, "next"},
		"release on a wrong date":  {commandRelease, "0.5.16", "--date", "26/12/2026"},
		"release on no such day":   {commandRelease, "0.5.16", "--date", "2026-02-30"},
		"release on an empty date": {commandRelease, "0.5.16", "--date", ""},
		"release on a blank date":  {commandRelease, "0.5.16", "--date="},
		"release with a bad flag":  {commandRelease, "0.5.16", "--yes"},
		"notes without version":    {commandNotes},
		"notes of a tag with text": {commandNotes, "v0.5.16-final"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, fragments)
			got := changelog(t, dir, args...)
			if got.status != exitUsage || got.stdout != "" {
				t.Fatalf("status %d, stdout %q; want status %d and nothing on stdout", got.status, got.stdout, exitUsage)
			}
			if !strings.HasPrefix(got.stderr, "changelog: ") || !strings.Contains(got.stderr, "usage: changelog") {
				t.Errorf("stderr does not say what is wrong and how to call the command:\n%s", got.stderr)
			}
			requireUnchanged(t, dir, fragments)
		})
	}
}

func TestRunWithoutCommandPrintsUsage(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if status := run(nil, &stdout, &stderr, time.Now); status != exitUsage {
		t.Fatalf("status %d, want %d", status, exitUsage)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage: changelog") {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func TestRunHelp(t *testing.T) {
	t.Parallel()
	const longFlag = "--help"
	for _, args := range [][]string{{"help"}, {"-h"}, {longFlag}, {commandRelease, "-h"}, {commandNotes, longFlag}} {
		var stdout, stderr bytes.Buffer
		if status := run(args, &stdout, &stderr, time.Now); status != exitOK {
			t.Errorf("%v: status %d, want %d", args, status, exitOK)
		}
		if stdout.String() != usage || stderr.Len() != 0 {
			t.Errorf("%v: stdout %q, stderr %q", args, stdout.String(), stderr.String())
		}
	}
}

func TestRunOutsideARepository(t *testing.T) {
	t.Parallel()
	empty := t.TempDir()
	cases := map[string]struct {
		dir  string
		args []string
	}{
		"no such directory": {dir: filepath.Join(empty, "missing"), args: []string{commandCheck}},
		"no changelog.d":    {dir: empty, args: []string{commandCheck}},
		"no CHANGELOG.md":   {dir: empty, args: []string{commandNotes, "0.5.16"}},
	}
	for name, tc := range cases {
		got := changelog(t, tc.dir, tc.args...)
		if got.status != exitFailed || !strings.Contains(got.stderr, "is --dir the repository root?") {
			t.Errorf("%s: status %d, stderr %q", name, got.status, got.stderr)
		}
	}
}

// The fragments of this repository follow the rule the command enforces. The
// test repeats "make changelog-check" for whoever runs only "go test".
func TestRepositoryFragmentsAreValid(t *testing.T) {
	t.Parallel()
	got := changelog(t, filepath.Join("..", "..", ".."), commandCheck)
	if got.status != exitOK {
		t.Fatalf("changelog.d of the repository is not valid:\n%s", got.stderr)
	}
}

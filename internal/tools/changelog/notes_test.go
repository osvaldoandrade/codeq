package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const releasedChangelog = changelogIntro + `
## [0.6.0] - 2027-01-15

### Breaking changes

- attempts counts deliveries.

## [0.5.16] - 2026-12-26

### Added

- Every release has a changelog section.

## [0.5.1] - 2026-07-01

Written by hand, before the fragments.
`

func TestNotesPrintsOneSection(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, nil)
	writeFile(t, dir, changelogFile, releasedChangelog)

	requireNotes(t, dir, "0.6.0", "### Breaking changes\n\n- attempts counts deliveries.\n")
	requireNotes(t, dir, "0.5.16", "### Added\n\n- Every release has a changelog section.\n")
	requireNotes(t, dir, "v0.5.1", "Written by hand, before the fragments.\n")
}

func TestNotesFailsForAVersionWithoutSection(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, nil)
	writeFile(t, dir, changelogFile, releasedChangelog)

	for _, version := range []string{"0.5.15", "0.5.160", "0.6.0-rc.1", "6.0.0"} {
		got := changelog(t, dir, commandNotes, version)
		want := "changelog: CHANGELOG.md has no section for " + version + "; run \"make changelog-release VERSION=" + version + "\" and commit the result\n"
		if got.status != exitFailed || got.stdout != "" || got.stderr != want {
			t.Errorf("notes %s: status %d, stdout %q, stderr %q", version, got.status, got.stdout, got.stderr)
		}
	}
}

// failingWriter is a standard output that cannot be written, such as a full
// disk behind the redirect of the release workflow.
type failingWriter struct{}

var errDiskFull = errors.New("no space left on device")

func (failingWriter) Write([]byte) (int, error) { return 0, errDiskFull }

func TestNotesFailsWhenItCannotPrint(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, nil)
	writeFile(t, dir, changelogFile, releasedChangelog)

	var stderr strings.Builder
	status := run([]string{commandNotes, "0.5.16", "--dir", dir}, failingWriter{}, &stderr, time.Now)
	if status != exitFailed || !strings.Contains(stderr.String(), errDiskFull.Error()) {
		t.Fatalf("status %d, stderr %q; want status %d and the write error", status, stderr.String(), exitFailed)
	}
}

func TestUnwrap(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want string }{
		"a wrapped bullet becomes one line": {
			in: `- From the next release attempts
  counts deliveries, so maxAttempts: N
  gives N deliveries.`,
			want: `- From the next release attempts counts deliveries, so maxAttempts: N gives N deliveries.`,
		},
		"each bullet keeps its own line": {
			in: `- One,
  wrapped.
- Two.
- Three,
  wrapped.`,
			want: `- One, wrapped.
- Two.
- Three, wrapped.`,
		},
		"nested bullets and numbered steps keep their lines": {
			in: `- The next release removes:
  - redisAddr, which is
    unused;
  * redisPassword.
  1. Delete them,
     then restart.
  2) Upgrade.`,
			want: `- The next release removes:
  - redisAddr, which is unused;
  * redisPassword.
  1. Delete them, then restart.
  2) Upgrade.`,
		},
		"a blank line ends the paragraph": {
			in: `- A first paragraph,
  wrapped.

  A second paragraph,
  wrapped too.`,
			want: `- A first paragraph, wrapped.

  A second paragraph, wrapped too.`,
		},
		"headings stand alone": {
			in: `### Added
- One,
  wrapped.
### Fixed

- Two.`,
			want: `### Added
- One, wrapped.
### Fixed

- Two.`,
		},
		"fenced code is left as written": {
			in: "- Set the mode:\n" +
				"  ```yaml\n" +
				"  raft:\n" +
				"    enabled: true\n" +
				"  ```\n" +
				"  and restart\n" +
				"  every node.\n" +
				"- A tilde fence:\n" +
				"  ~~~\n" +
				"  - not a bullet\n" +
				"  ~~~",
			want: "- Set the mode:\n" +
				"  ```yaml\n" +
				"  raft:\n" +
				"    enabled: true\n" +
				"  ```\n" +
				"  and restart every node.\n" +
				"- A tilde fence:\n" +
				"  ~~~\n" +
				"  - not a bullet\n" +
				"  ~~~",
		},
		"table rows and quotes are not merged": {
			in: `- The limits:
  | Limit | Default |
  |---|---|
  | body | 1 MiB |
  after the table
- As the ADR says:
  > a minor release
  only adds.`,
			want: `- The limits:
  | Limit | Default |
  |---|---|
  | body | 1 MiB |
  after the table
- As the ADR says:
  > a minor release only adds.`,
		},
		"a line that starts with a code span or an issue number is text": {
			in:   "- The key\n  `redisAddr` is removed, see\n  #771 and\n  -- this dash.",
			want: "- The key `redisAddr` is removed, see #771 and -- this dash.",
		},
		"prose outside a list is joined too": {
			in: `Written by hand,
on two lines.

No incompatible changes.`,
			want: `Written by hand, on two lines.

No incompatible changes.`,
		},
		"a rule is not text": {
			in: `Before the rule,
on two lines.
---
After the rule,
on two lines.`,
			want: `Before the rule, on two lines.
---
After the rule, on two lines.`,
		},
		// Only a marker of the same character, at least as long and alone on
		// its line, closes a fenced block.
		"a longer fence holds a shorter one": {
			in: "- An example:\n" +
				"  ````markdown\n" +
				"  ```yaml\n" +
				"  cluster:\n" +
				"    enabled: true\n" +
				"  ```\n" +
				"  ````\n" +
				"  after the block,\n" +
				"  wrapped.",
			want: "- An example:\n" +
				"  ````markdown\n" +
				"  ```yaml\n" +
				"  cluster:\n" +
				"    enabled: true\n" +
				"  ```\n" +
				"  ````\n" +
				"  after the block, wrapped.",
		},
		"a backtick fence holds a line of tildes": {
			in: "- Backticks around tildes:\n" +
				"  ```\n" +
				"  line one\n" +
				"  ~~~ banner\n" +
				"  line two\n" +
				"  line three\n" +
				"  ```\n" +
				"- A later bullet that is\n" +
				"  wrapped.",
			want: "- Backticks around tildes:\n" +
				"  ```\n" +
				"  line one\n" +
				"  ~~~ banner\n" +
				"  line two\n" +
				"  line three\n" +
				"  ```\n" +
				"- A later bullet that is wrapped.",
		},
		"a tilde fence holds a line of backticks": {
			in: "- Tildes around backticks:\n" +
				"  ~~~\n" +
				"  line one\n" +
				"  ```\n" +
				"  line two\n" +
				"  line three\n" +
				"  ~~~\n" +
				"- A later bullet that is\n" +
				"  wrapped.",
			want: "- Tildes around backticks:\n" +
				"  ~~~\n" +
				"  line one\n" +
				"  ```\n" +
				"  line two\n" +
				"  line three\n" +
				"  ~~~\n" +
				"- A later bullet that is wrapped.",
		},
		"a marker with text after it does not close a fence, a longer one does": {
			in: "```\n" +
				"line one\n" +
				"```yaml\n" +
				"line two\n" +
				"`````\n" +
				"text after the block,\n" +
				"wrapped.",
			want: "```\n" +
				"line one\n" +
				"```yaml\n" +
				"line two\n" +
				"`````\n" +
				"text after the block, wrapped.",
		},
		"three backticks that open inline code are text": {
			in:   "- The marker\n  ```a``` opens no block,\n  so this line is joined.",
			want: "- The marker ```a``` opens no block, so this line is joined.",
		},
		"a table needs no outer pipes": {
			in: `- The limits:
  key | default
  --- | ---
  body | 1 MiB
  lease | 12 h
- The next bullet,
  wrapped.

Left | Right
:--- | ---:
a | b

Text after the table,
wrapped.`,
			want: `- The limits:
  key | default
  --- | ---
  body | 1 MiB
  lease | 12 h
- The next bullet, wrapped.

Left | Right
:--- | ---:
a | b

Text after the table, wrapped.`,
		},
		"a pipe in a sentence makes no table": {
			in:   "- Run\n  `codeq task list | jq .` and\n  read the output.",
			want: "- Run `codeq task list | jq .` and read the output.",
		},
		"nothing": {in: "", want: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := strings.Join(unwrap(strings.Split(tc.in, "\n")), "\n")
			if got != tc.want {
				t.Errorf("unwrap:\n--- got\n%s\n--- want\n%s", got, tc.want)
			}
		})
	}
}

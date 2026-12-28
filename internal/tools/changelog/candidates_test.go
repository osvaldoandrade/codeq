package main

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// cut releases a version and fails the test when that is refused.
func cut(t *testing.T, dir, version, date string) result {
	t.Helper()
	got := changelog(t, dir, commandRelease, version, "--date", date)
	if got.status != exitOK || got.stderr != "" {
		t.Fatalf("release %s: status %d, stderr:\n%s", version, got.status, got.stderr)
	}
	return got
}

// A release that had candidates ends with the documents of one that had none:
// whoever reads the section of 1.0.0 comes from 0.9.0, and finds all of it.
func TestFinalReleaseTakesOverItsCandidates(t *testing.T) {
	t.Parallel()
	before := map[string]string{"added-1-before.md": "- Something in the release before.\n"}
	steps := []struct {
		version, date string
		fragments     map[string]string
	}{
		{"1.0.0-rc.1", "2027-06-01", map[string]string{
			"breaking-2-name.md":    "- A thing has a new name.\n  Change it:\n\n  ```bash\n  ### not a heading\n  codeq rename\n  ```\n",
			"added-3-thing.md":      "- A thing.\n- A second bullet.\n",
			"deprecated-4-old.md":   "- The old name is deprecated.\n",
			"upcoming-5-removal.md": "- The next release removes the old name.\n",
		}},
		{"1.0.0-rc.2", "2027-06-08", map[string]string{
			"fixed-6-crash.md":      "- A crash.\n",
			"added-7-late.md":       "- A late thing.\n  - With a nested bullet.\n",
			"upcoming-8-another.md": "- The next release removes another name.\n",
		}},
		{"1.0.0", "2027-06-22", map[string]string{
			"security-9-token.md":    "- Tokens are checked.\n",
			"breaking-10-default.md": "- A default is another.\n",
			"changed-11-order.md":    "- The order is another.\n",
			"removed-12-option.md":   "- An option is gone.\n",
		}},
	}

	inSteps, atOnce := newRepo(t, before), newRepo(t, before)
	all := map[string]string{}
	cut(t, inSteps, "0.9.0", "2027-05-01")
	cut(t, atOnce, "0.9.0", "2027-05-01")
	var last result
	for _, step := range steps {
		addFragments(t, inSteps, step.fragments)
		maps.Copy(all, step.fragments)
		last = cut(t, inSteps, step.version, step.date)
		if step.version == "1.0.0-rc.2" {
			// A candidate says what came after the one before it.
			requireNotes(t, inSteps, step.version, "### Added\n\n- A late thing.\n  - With a nested bullet.\n\n"+
				"### Fixed\n\n- A crash.\n\n### Announced for the next release\n\n- The next release removes another name.\n")
		}
	}
	addFragments(t, atOnce, all)
	cut(t, atOnce, "1.0.0", "2027-06-22")

	for _, name := range []string{changelogFile, upgradingFile, chartFile} {
		requireFile(t, inSteps, name, readFile(t, atOnce, name))
	}
	if left := fragmentFiles(t, inSteps); !slices.Equal(left, []string{fragmentsReadme}) {
		t.Errorf("changelog.d after the release holds %v, want only the README", left)
	}
	if want := "CHANGELOG.md and UPGRADING.md: added the section of 1.0.0 (2027-06-22) from the sections of 1.0.0-rc.1 and 1.0.0-rc.2 and from 4 fragments, now deleted\n" +
		"helm/codeq/Chart.yaml: the chart installs 1.0.0\n"; last.stdout != want {
		t.Errorf("release printed %q, want %q", last.stdout, want)
	}
}

// Two weeks can pass without a change. The final release then has what its
// candidates had, and other releases may have come in between.
func TestFinalReleaseNeedsNoFragmentAfterACandidate(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"added-3-first.md": "- First.\n"})
	cut(t, dir, "1.0.0-rc.1", "2027-05-31")
	addFragments(t, dir, map[string]string{"added-2-second.md": "- Second.\n"})
	cut(t, dir, "1.0.0-rc.2", "2027-06-01")
	addFragments(t, dir, map[string]string{"fixed-2-fix.md": "- A fix of the line before.\n"})
	cut(t, dir, "0.9.1", "2027-06-02")
	addFragments(t, dir, map[string]string{"added-1-third.md": "- Third.\n"})
	cut(t, dir, "1.0.0-rc.10", "2027-06-03")
	addFragments(t, dir, map[string]string{"changed-3-other.md": "- Of another release.\n"})
	cut(t, dir, "1.1.0-rc.1", "2027-06-04")

	got := cut(t, dir, "v1.0.0", "2027-06-20")
	if want := "from the sections of 1.0.0-rc.1, 1.0.0-rc.2 and 1.0.0-rc.10, now deleted\n"; !strings.Contains(got.stdout, want) {
		t.Errorf("release printed %q, want %q in it", got.stdout, want)
	}
	requireFile(t, dir, changelogFile, changelogIntro+
		"\n## [1.0.0] - 2027-06-20\n\n### Added\n\n- First.\n- Second.\n- Third.\n"+
		"\n## [1.1.0-rc.1] - 2027-06-04\n\n### Changed\n\n- Of another release.\n"+
		"\n## [0.9.1] - 2027-06-02\n\n### Fixed\n\n- A fix of the line before.\n")
	requireFile(t, dir, upgradingFile, upgradingIntro+
		"\n## 0.9.1\n\nNo incompatible changes.\n"+
		"\n## 1.1.0-rc.1\n\nNo incompatible changes.\n"+
		"\n## 1.0.0\n\nNo incompatible changes.\n")
}

// Somebody corrects the section of a candidate after it was cut, in one of the
// documents, and writes a few words above it. The correction stays, and the words
// are about the candidate.
func TestFinalReleaseKeepsWhatWasCorrectedInACandidate(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"breaking-1-name.md": "- A thing has a new name.\n"})
	cut(t, dir, "1.0.0-rc.1", "2027-06-01")
	const heading = "## [1.0.0-rc.1] - 2027-06-01\n"
	writeFile(t, dir, changelogFile, strings.Replace(readFile(t, dir, changelogFile), heading,
		heading+"\nThis candidate is there to be tried.\n\nDo not keep data in it.\n", 1))
	writeFile(t, dir, upgradingFile, strings.Replace(readFile(t, dir, upgradingFile), "- A thing has a new name.",
		"- A thing has a new name. Change it in your scripts.  ", 1)+"\n"+headingNextRelease+"\n\n")

	got := cut(t, dir, "1.0.0", "2027-06-20")
	if want := "CHANGELOG.md and UPGRADING.md: added the section of 1.0.0 (2027-06-20) from the section of 1.0.0-rc.1, now deleted\n" +
		"CHANGELOG.md: the introduction of 1.0.0-rc.1 was left out:\n" +
		"  This candidate is there to be tried.\n\n  Do not keep data in it.\n" +
		"helm/codeq/Chart.yaml: the chart installs 1.0.0\n"; got.stdout != want {
		t.Errorf("release printed %q, want %q", got.stdout, want)
	}
	requireFile(t, dir, changelogFile, changelogIntro+"\n## [1.0.0] - 2027-06-20\n\n### Breaking changes\n\n- A thing has a new name.\n")
	requireFile(t, dir, upgradingFile, upgradingIntro+"\n## 1.0.0\n\n### What breaks in this release\n\n- A thing has a new name. Change it in your scripts.\n")
}

// What the command cannot place, it does not guess.
func TestFinalReleaseIsRefusedWhenACandidateIsUnclear(t *testing.T) {
	t.Parallel()
	const correct = "; correct it by hand and run this again"
	cases := map[string]struct {
		file, old, with string // what somebody changed by hand
		version         string
		stderr          string
	}{
		"a heading of its own": {
			file: changelogFile, old: "### Added", with: "### Known issues", version: "1.0.0",
			stderr: `CHANGELOG.md, the section of 1.0.0-rc.1: line 17 has a heading that a release does not have, "### Known issues"` + correct,
		},
		"text between the bullets": {
			file: changelogFile, old: "- A thing.\n", with: "- A thing.\n\nMore about it.\n", version: "1.0.0",
			stderr: `CHANGELOG.md, the section of 1.0.0-rc.1: line 21 is neither a bullet ("- " and text) nor its continuation (two spaces and text)` + correct,
		},
		"text above the bullets": {
			file: upgradingFile, old: headingBreaks + "\n", with: headingBreaks + "\n\nRead this first.\n", version: "1.0.0",
			stderr: `UPGRADING.md, the section of 1.0.0-rc.1: line 9 does not start a bullet with "- "` + correct,
		},
		"no section in UPGRADING.md": {
			file: upgradingFile, old: "\n## 1.0.0-rc.2\n\nNo incompatible changes.\n", version: "1.0.0",
			stderr: "CHANGELOG.md has sections for these candidates of 1.0.0: 1.0.0-rc.1 and 1.0.0-rc.2; and UPGRADING.md for these: 1.0.0-rc.1",
		},
		"no section in CHANGELOG.md": {
			file: changelogFile, old: "[1.0.0-rc.", with: "[1.0.1-rc.", version: "1.0.0",
			stderr: "CHANGELOG.md has sections for these candidates of 1.0.0: none; and UPGRADING.md for these: 1.0.0-rc.1 and 1.0.0-rc.2",
		},
		"a candidate after the final release": {
			file: changelogFile, old: "[1.0.0-rc.2]", with: "[1.0.0]", version: "1.0.0-rc.3",
			stderr: "CHANGELOG.md already has a section for 1.0.0",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newRepo(t, map[string]string{"breaking-1-name.md": "- A thing has a new name.\n", "added-2-thing.md": "- A thing.\n"})
			cut(t, dir, "1.0.0-rc.1", "2027-06-01")
			addFragments(t, dir, map[string]string{"fixed-3-late.md": "- A late fix.\n"})
			cut(t, dir, "1.0.0-rc.2", "2027-06-02")

			text := readFile(t, dir, tc.file)
			if !strings.Contains(text, tc.old) {
				t.Fatalf("%q is not in %s:\n%s", tc.old, tc.file, text)
			}
			writeFile(t, dir, tc.file, strings.ReplaceAll(text, tc.old, tc.with))
			after := map[string]string{fragmentsDir + "/fixed-4-last.md": "- The last fix.\n"}
			writeFile(t, dir, fragmentsDir+"/fixed-4-last.md", "- The last fix.\n")
			for _, doc := range []string{changelogFile, upgradingFile, chartFile} {
				after[doc] = readFile(t, dir, doc)
			}

			got := changelog(t, dir, commandRelease, tc.version)
			if want := "changelog: " + tc.stderr + "\n"; got.status != exitFailed || got.stdout != "" || got.stderr != want {
				t.Errorf("status %d, stdout %q, stderr\n%s\nwant status %d and\n%s", got.status, got.stdout, got.stderr, exitFailed, want)
			}
			for name, content := range after {
				requireFile(t, dir, name, content)
			}
		})
	}
}

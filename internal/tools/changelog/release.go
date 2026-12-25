package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	changelogFile = "CHANGELOG.md"
	upgradingFile = "UPGRADING.md"
)

// Headings and lines of an UPGRADING.md section.
const (
	headingBreaks      = "### What breaks in this release"
	headingNextRelease = "### What the next release will change"
	nothingBreaks      = "No incompatible changes."
)

// releaseHeading matches the heading of a CHANGELOG.md section and captures
// its version: "## [0.5.16] - 2026-12-26".
var releaseHeading = regexp.MustCompile(`^## \[([^\]]+)\]`)

// errNoFragments stops a release that would publish an empty section.
var errNoFragments = errors.New(fragmentsDir + " has no fragments: there is nothing to release")

// duplicateSection stops a release whose section is already written, which
// would otherwise appear twice.
type duplicateSection struct {
	file    string
	version string
}

func (e *duplicateSection) Error() string {
	return fmt.Sprintf("%s already has a section for %s", e.file, e.version)
}

// document is one of the two files a release rewrites.
type document struct {
	name  string
	lines []string
}

// release moves the fragments into a new section of CHANGELOG.md and of
// UPGRADING.md. Both documents are built before either is written, and the
// fragments are deleted last, so a refused release changes nothing.
func release(repo *os.Root, opts options, stdout io.Writer) error {
	fragments, err := loadFragments(repo)
	if err != nil {
		return err
	}
	if len(fragments) == 0 {
		return errNoFragments
	}
	documents, err := releaseDocuments(repo, opts, fragments)
	if err != nil {
		return err
	}
	for _, doc := range documents {
		if err = writeLines(repo, doc.name, doc.lines); err != nil {
			return err
		}
	}
	for _, f := range fragments {
		if err = repo.Remove(fragmentsDir + "/" + f.file); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "%s and %s: added the section of %s (%s) from %s, now deleted\n",
		changelogFile, upgradingFile, opts.version, opts.date, countFragments(len(fragments)))
	return nil
}

// releaseDocuments returns both documents with the section of the release
// added. It writes nothing.
func releaseDocuments(repo *os.Root, opts options, fragments []fragment) ([]document, error) {
	changelog, err := readLines(repo, changelogFile)
	if err != nil {
		return nil, err
	}
	upgrading, err := readLines(repo, upgradingFile)
	if err != nil {
		return nil, err
	}
	if changelog, err = addChangelogSection(changelog, opts.version, opts.date, fragments); err != nil {
		return nil, err
	}
	if upgrading, err = addUpgradeSection(upgrading, opts.version, fragments); err != nil {
		return nil, err
	}
	return []document{
		{name: changelogFile, lines: changelog},
		{name: upgradingFile, lines: upgrading},
	}, nil
}

// addChangelogSection inserts the section of a release above the previous
// one, below the title and the introduction. Only the categories that have
// fragments get a subsection.
func addChangelogSection(doc []string, version, date string, fragments []fragment) ([]string, error) {
	if _, _, found := findRelease(doc, version); found {
		return nil, &duplicateSection{file: changelogFile, version: version}
	}
	section := []string{"## [" + version + "] - " + date}
	for _, c := range categories {
		if bullets := bulletsOf(fragments, c.name); len(bullets) > 0 {
			section = append(section, "", "### "+c.heading, "")
			section = append(section, bullets...)
		}
	}
	newest := slices.IndexFunc(doc, releaseHeading.MatchString)
	if newest < 0 {
		newest = len(doc)
	}
	return insertSection(doc, newest, section), nil
}

// addUpgradeSection appends the section of a release: what breaks in it and
// what the next release will change. A release where nothing breaks says so,
// because an operator reads every section between two versions.
func addUpgradeSection(doc []string, version string, fragments []fragment) ([]string, error) {
	heading := "## " + version
	if slices.ContainsFunc(doc, func(line string) bool { return strings.TrimSpace(line) == heading }) {
		return nil, &duplicateSection{file: upgradingFile, version: version}
	}
	section := []string{heading, ""}
	if breaks := bulletsOf(fragments, categoryBreaking); len(breaks) > 0 {
		section = append(section, headingBreaks, "")
		section = append(section, breaks...)
	} else {
		section = append(section, nothingBreaks)
	}
	if next := bulletsOf(fragments, categoryUpcoming); len(next) > 0 {
		section = append(section, "", headingNextRelease, "")
		section = append(section, next...)
	}
	return insertSection(doc, len(doc), section), nil
}

// findRelease returns the lines of the CHANGELOG.md section of a version:
// doc[start] is its heading and doc[end] the heading of the release before
// it, or the end of the document.
func findRelease(doc []string, version string) (start, end int, found bool) {
	start = slices.IndexFunc(doc, func(line string) bool {
		match := releaseHeading.FindStringSubmatch(line)
		return match != nil && match[1] == version
	})
	if start < 0 {
		return 0, 0, false
	}
	end = len(doc)
	if next := slices.IndexFunc(doc[start+1:], releaseHeading.MatchString); next >= 0 {
		end = start + 1 + next
	}
	return start, end, true
}

// insertSection puts section before doc[at], with exactly one blank line on
// each side of it.
func insertSection(doc []string, at int, section []string) []string {
	before, after := trimBlank(doc[:at]), trimBlank(doc[at:])
	out := make([]string, 0, len(before)+len(section)+len(after)+2)
	out = append(out, before...)
	if len(before) > 0 {
		out = append(out, "")
	}
	out = append(out, section...)
	if len(after) > 0 {
		out = append(out, "")
		out = append(out, after...)
	}
	return out
}

// trimBlank returns lines without the blank lines at its start and end.
func trimBlank(lines []string) []string {
	for len(lines) > 0 && isBlank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && isBlank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func readLines(repo *os.Root, name string) ([]string, error) {
	data, err := repo.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return splitLines(string(data)), nil
}

// writeLines replaces the content of a document that already exists. It never
// creates one: both documents are part of the repository, and a missing one
// means --dir is not the repository root.
func writeLines(repo *os.Root, name string, lines []string) error {
	file, err := repo.OpenFile(name, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err = file.WriteString(strings.Join(trimBlank(lines), "\n") + "\n"); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

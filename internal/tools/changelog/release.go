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
	// chartFile names the release that the Helm chart installs, so it moves
	// with the release.
	chartFile = "helm/codeq/Chart.yaml"
)

// Headings and lines of an UPGRADING.md section.
const (
	headingBreaks      = "### What breaks in this release"
	headingNextRelease = "### What the next release will change"
	nothingBreaks      = "No incompatible changes."
)

// The headings of a section, which capture its version: "## [0.5.16] - 2026-12-26"
// in CHANGELOG.md and "## 0.5.16" in UPGRADING.md.
var (
	releaseHeading = regexp.MustCompile(`^## \[([^\]]+)\]`)
	upgradeHeading = regexp.MustCompile(`^## (\S+)\s*$`)
)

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

// missingField stops a release whose chart does not say which release it is
// for: it would be published as an older one.
type missingField struct {
	file  string
	field string
}

func (e *missingField) Error() string {
	return fmt.Sprintf("%s has no line that begins with %q", e.file, e.field+":")
}

// halfWritten is a failure that came after the release began to write. What
// it wrote stays on disk, so the message says how to get back.
type halfWritten struct{ cause error }

func (e *halfWritten) Error() string {
	return e.cause.Error() + "\nthe release is half written: restore " + changelogFile + ", " +
		upgradingFile + ", " + chartFile + " and " + fragmentsDir + " from git, fix the cause and run it again"
}

func (e *halfWritten) Unwrap() error { return e.cause }

// document is one of the files a release rewrites.
type document struct {
	name  string
	lines []string
}

// release moves the fragments into a new section of CHANGELOG.md and of
// UPGRADING.md, and gives the Helm chart the version of the release. A final
// release also takes over the sections of its candidates. Every document is
// built, and opened for writing, before any is changed, and the fragments are
// deleted last: a release that is refused, or that cannot write a document,
// changes nothing.
func release(repo *os.Root, opts options, stdout io.Writer) error {
	fragments, err := loadFragments(repo)
	if err != nil {
		return err
	}
	documents, candidates, err := releaseDocuments(repo, opts, fragments)
	if err != nil {
		return err
	}
	if err = writeDocuments(repo, documents); err != nil {
		return err
	}
	for _, f := range fragments {
		if err = repo.Remove(fragmentsDir + "/" + f.file); err != nil {
			return &halfWritten{cause: err}
		}
	}
	fmt.Fprintf(stdout, "%s and %s: added the section of %s (%s) from %s, now deleted\n",
		changelogFile, upgradingFile, opts.version, opts.date, sourcesOf(candidates.versions, fragments))
	printIntroductions(stdout, candidates.introductions)
	fmt.Fprintf(stdout, "%s: the chart installs %s\n", chartFile, opts.version)
	return nil
}

// releaseDocuments returns both documents with the section of the release
// added, and the metadata of the chart with its version. It writes nothing. It
// also returns which candidates of the release are in that section.
func releaseDocuments(repo *os.Root, opts options, fragments []fragment) ([]document, *takenOver, error) {
	changelog, candidates, err := withoutCandidates(repo, changelogLayout(), opts.version)
	if err != nil {
		return nil, nil, err
	}
	upgrading, inUpgrading, err := withoutCandidates(repo, upgradingLayout(), opts.version)
	if err != nil {
		return nil, nil, err
	}
	chart, err := readLines(repo, chartFile)
	if err != nil {
		return nil, nil, err
	}
	if !slices.Equal(candidates.versions, inUpgrading.versions) {
		return nil, nil, &differentCandidates{version: opts.version, changelog: candidates.versions, upgrading: inUpgrading.versions}
	}
	if len(fragments) == 0 && len(candidates.versions) == 0 {
		return nil, nil, errNoFragments
	}
	if changelog, err = addChangelogSection(changelog, opts.version, opts.date, slices.Concat(candidates.lists, fragments)); err != nil {
		return nil, nil, err
	}
	if upgrading, err = addUpgradeSection(upgrading, opts.version, slices.Concat(inUpgrading.lists, fragments)); err != nil {
		return nil, nil, err
	}
	if err = setChartVersion(chart, opts.version); err != nil {
		return nil, nil, err
	}
	candidates.introductions = slices.Concat(candidates.introductions, inUpgrading.introductions)
	return []document{
		{name: changelogFile, lines: changelog},
		{name: upgradingFile, lines: upgrading},
		{name: chartFile, lines: chart},
	}, candidates, nil
}

// withoutCandidates reads a document and takes the sections of the candidates of
// a version out of it.
func withoutCandidates(repo *os.Root, l layout, version string) ([]string, *takenOver, error) {
	doc, err := readLines(repo, l.file)
	if err != nil {
		return nil, nil, err
	}
	return l.takeOver(doc, version)
}

// setChartVersion writes a version into the lines of a Chart.yaml: as the one
// of the chart, and as the one of the server that it installs.
func setChartVersion(chart []string, version string) error {
	for _, field := range []string{"version", "appVersion"} {
		line := slices.IndexFunc(chart, func(line string) bool { return strings.HasPrefix(line, field+":") })
		if line < 0 {
			return &missingField{file: chartFile, field: field}
		}
		chart[line] = fmt.Sprintf("%s: %q", field, version)
	}
	return nil
}

// addChangelogSection inserts the section of a release above the previous
// one, below the title and the introduction. Only the categories that have
// fragments get a subsection.
func addChangelogSection(doc []string, version, date string, fragments []fragment) ([]string, error) {
	// A candidate comes before its final release, never after it.
	final, _, _ := strings.Cut(version, candidateMark)
	for _, written := range []string{version, final} {
		if _, _, found := findRelease(doc, written); found {
			return nil, &duplicateSection{file: changelogFile, version: written}
		}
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
	if breaks := append(bulletsOf(fragments, categoryBreaking), bulletsOf(fragments, categoryRemoved)...); len(breaks) > 0 {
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
	for _, s := range spans(doc, releaseHeading) {
		if s.version == version {
			return s.start, s.end, true
		}
	}
	return 0, 0, false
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

// writeDocuments replaces the content of documents that already exist. It
// never creates one: both are part of the repository, and a missing one means
// --dir is not the repository root. Every document is opened before any is
// changed, so one that cannot be written stops the release with nothing
// changed.
func writeDocuments(repo *os.Root, documents []document) error {
	files := make([]*os.File, 0, len(documents))
	defer func() {
		for _, file := range files {
			_ = file.Close() // rewrite closed it already, unless a step before it failed
		}
	}()
	for _, doc := range documents {
		file, err := repo.OpenFile(doc.name, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		files = append(files, file)
	}
	for i, doc := range documents {
		if err := rewrite(files[i], doc.lines); err != nil {
			return &halfWritten{cause: err}
		}
	}
	return nil
}

// rewrite replaces the content of an open document and closes it.
func rewrite(file *os.File, lines []string) error {
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.WriteString(strings.Join(trimBlank(lines), "\n") + "\n"); err != nil {
		return err
	}
	return file.Close()
}

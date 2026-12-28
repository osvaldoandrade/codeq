package main

import (
	"cmp"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A release candidate has a section of its own, and the first one uses up the
// fragments. The section of the final release has to name everything since the
// final release before it, so it takes over what the sections of its candidates
// say, and those go. This is done in each document apart: a correction that
// somebody made by hand in one of them stays.

// candidateMark is between the version of the final release and the number of a
// candidate: 1.0.0-rc.2.
const candidateMark = "-rc."

// layout is how a document writes the section of a release.
type layout struct {
	file       string
	heading    *regexp.Regexp    // of a section; it captures the version
	categories map[string]string // the category of a list, by the heading above it
}

func changelogLayout() layout {
	headings := make(map[string]string, len(categories))
	for _, c := range categories {
		headings["### "+c.heading] = c.name
	}
	return layout{file: changelogFile, heading: releaseHeading, categories: headings}
}

func upgradingLayout() layout {
	return layout{file: upgradingFile, heading: upgradeHeading, categories: map[string]string{
		headingBreaks:      categoryBreaking,
		headingNextRelease: categoryUpcoming,
	}}
}

// span is where a document has the section of a release: doc[start] is its heading,
// and doc[end] is the heading of the next one or the end of the document.
type span struct {
	version    string
	start, end int
}

// spans lists the sections of a document from the top to the bottom.
func spans(doc []string, heading *regexp.Regexp) []span {
	var all []span
	for i, line := range doc {
		match := heading.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if len(all) > 0 {
			all[len(all)-1].end = i
		}
		all = append(all, span{version: match[1], start: i, end: len(doc)})
	}
	return all
}

// takenOver is what a document said about the candidates of a release.
type takenOver struct {
	versions      []string   // of the candidates, the first one first
	lists         []fragment // as if each had come in a fragment, in that order
	introductions []introduction
}

// introduction is what somebody wrote above the changes of a candidate. It is
// about the candidate, for instance what it is there for, so the final release
// does not take it over.
type introduction struct {
	file      string
	candidate string
	lines     []string
}

// unreadableSection stops a release when the section of a candidate holds
// something that this command did not write: it cannot tell where that belongs.
type unreadableSection struct {
	file      string
	candidate string
	reason    string
}

func (e *unreadableSection) Error() string {
	return fmt.Sprintf("%s, the section of %s: %s; correct it by hand and run this again", e.file, e.candidate, e.reason)
}

// differentCandidates stops a release when one document lacks the section of a
// candidate that the other has: the final section would lack its changes.
type differentCandidates struct {
	version              string
	changelog, upgrading []string
}

func (e *differentCandidates) Error() string {
	return fmt.Sprintf("%s has sections for these candidates of %s: %s; and %s for these: %s",
		changelogFile, e.version, enumerate(e.changelog), upgradingFile, enumerate(e.upgrading))
}

// takeOver removes the sections of the candidates of a version from a document
// and returns the rest, and what they said.
func (l layout) takeOver(doc []string, version string) ([]string, *takenOver, error) {
	found := slices.DeleteFunc(spans(doc, l.heading), func(s span) bool {
		return !strings.HasPrefix(s.version, version+candidateMark)
	})
	rest := slices.Clone(doc)
	for _, s := range slices.Backward(found) {
		rest = slices.Delete(rest, s.start, s.end)
	}

	slices.SortStableFunc(found, func(a, b span) int {
		return cmp.Compare(candidateNumber(a.version), candidateNumber(b.version))
	})
	taken := &takenOver{}
	for _, s := range found {
		if err := l.read(doc, s, taken); err != nil {
			return nil, nil, err
		}
	}
	return rest, taken, nil
}

func candidateNumber(version string) int {
	_, digits, _ := strings.Cut(version, candidateMark)
	number, _ := strconv.Atoi(digits) // one that is out of range is the highest
	return number
}

// read adds what the section of a candidate says.
func (l layout) read(doc []string, s span, to *takenOver) error {
	to.versions = append(to.versions, s.version)

	var bounds []int // where each list begins, and the end of the last one
	for i := s.start + 1; i < s.end; i++ {
		if strings.HasPrefix(doc[i], "### ") {
			bounds = append(bounds, i)
		}
	}
	bounds = append(bounds, s.end)

	above := trimBlank(doc[s.start+1 : bounds[0]])
	if len(above) > 0 && !slices.Equal(above, []string{nothingBreaks}) {
		to.introductions = append(to.introductions, introduction{file: l.file, candidate: s.version, lines: above})
	}
	for i, start := range bounds[:len(bounds)-1] {
		heading, list := strings.TrimSpace(doc[start]), slices.Clone(doc[start+1:bounds[i+1]])
		if len(trimBlank(list)) == 0 {
			continue
		}
		category, known := l.categories[heading]
		if !known {
			return &unreadableSection{file: l.file, candidate: s.version, reason: fmt.Sprintf("line %d has a heading that a release does not have, %q", start+1, heading)}
		}
		// Lines count from 1, and the list begins on the one below the heading.
		lines, reason := parseBullets(list, start+2)
		if reason != "" {
			return &unreadableSection{file: l.file, candidate: s.version, reason: reason}
		}
		to.lists = append(to.lists, fragment{category: category, lines: lines})
	}
	return nil
}

// sourcesOf says where the section of a release comes from.
func sourcesOf(candidates []string, fragments []fragment) string {
	var sources []string
	switch len(candidates) {
	case 0:
	case 1:
		sources = append(sources, "the section of "+candidates[0])
	default:
		sources = append(sources, "the sections of "+enumerate(candidates))
	}
	if len(fragments) > 0 {
		sources = append(sources, countFragments(len(fragments)))
	}
	return strings.Join(sources, " and from ")
}

// printIntroductions says what the section of the final release does not have.
func printIntroductions(w io.Writer, all []introduction) {
	for _, intro := range all {
		fmt.Fprintf(w, "%s: the introduction of %s was left out:\n", intro.file, intro.candidate)
		for _, line := range intro.lines {
			fmt.Fprintln(w, strings.TrimRight("  "+line, " "))
		}
	}
}

// enumerate is "none", "a", "a and b" or "a, b and c".
func enumerate(names []string) string {
	switch n := len(names); n {
	case 0:
		return "none"
	case 1:
		return names[0]
	default:
		return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
}

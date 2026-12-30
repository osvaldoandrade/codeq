package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// A release candidate has a section of its own, and the first one uses up the
// fragments. The section of the final release has to name everything since the
// final release before it, so it takes over what the sections of its candidates
// say, and those go. A correction that somebody made by hand in one of them stays.

// candidateMark is between the version of the final release and the number of a
// candidate: 1.0.0-rc.2.
const candidateMark = "-rc."

// span is where the changelog has the section of a release: doc[start] is its
// heading, and doc[end] is the heading of the next one or the end of the document.
type span struct {
	version    string
	start, end int
}

// spans lists the sections of the changelog from the top to the bottom.
func spans(doc []string) []span {
	var all []span
	for i, line := range doc {
		match := releaseHeading.FindStringSubmatch(line)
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

// takenOver is what the changelog said about the candidates of a release.
type takenOver struct {
	versions      []string   // of the candidates, the first one first
	lists         []fragment // as if each had come in a fragment, in that order
	introductions []introduction
}

// introduction is what somebody wrote above the changes of a candidate. It is
// about the candidate, for instance what it is there for, so the final release
// does not take it over.
type introduction struct {
	candidate string
	lines     []string
}

// unreadableSection stops a release when the section of a candidate holds
// something that this command did not write: it cannot tell where that belongs.
type unreadableSection struct {
	candidate string
	reason    string
}

func (e *unreadableSection) Error() string {
	return fmt.Sprintf("%s, the section of %s: %s; correct it by hand and run this again", changelogFile, e.candidate, e.reason)
}

// takeOver removes the sections of the candidates of a version from the changelog
// and returns the rest, and what they said.
func takeOver(doc []string, version string) ([]string, *takenOver, error) {
	found := slices.DeleteFunc(spans(doc), func(s span) bool {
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
		if err := read(doc, s, taken); err != nil {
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
func read(doc []string, s span, to *takenOver) error {
	to.versions = append(to.versions, s.version)

	var bounds []int // where each list begins, and the end of the last one
	for i := s.start + 1; i < s.end; i++ {
		if strings.HasPrefix(doc[i], "### ") {
			bounds = append(bounds, i)
		}
	}
	bounds = append(bounds, s.end)

	if above := trimBlank(doc[s.start+1 : bounds[0]]); len(above) > 0 {
		to.introductions = append(to.introductions, introduction{candidate: s.version, lines: above})
	}
	for i, start := range bounds[:len(bounds)-1] {
		heading, list := strings.TrimSpace(doc[start]), slices.Clone(doc[start+1:bounds[i+1]])
		if len(trimBlank(list)) == 0 {
			continue
		}
		at := slices.IndexFunc(categories, func(c category) bool { return "### "+c.heading == heading })
		if at < 0 {
			return &unreadableSection{candidate: s.version, reason: fmt.Sprintf("line %d has a heading that a release does not have, %q", start+1, heading)}
		}
		// Lines count from 1, and the list begins on the one below the heading.
		lines, reason := parseBullets(list, start+2)
		if reason != "" {
			return &unreadableSection{candidate: s.version, reason: reason}
		}
		to.lists = append(to.lists, fragment{category: categories[at].name, lines: lines})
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
		fmt.Fprintf(w, "%s: the introduction of %s was left out:\n", changelogFile, intro.candidate)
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

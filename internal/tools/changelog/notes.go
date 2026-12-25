package main

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// missingSection is the answer of notes for a version that was never
// released through this command. The release workflow stops on it before it
// publishes anything.
type missingSection struct{ version string }

func (e *missingSection) Error() string {
	return fmt.Sprintf("%s has no section for %s; run \"make changelog-release VERSION=%s\" and commit the result",
		changelogFile, e.version, e.version)
}

// notes prints the body of the CHANGELOG.md section of one release.
func notes(repo *os.Root, opts options, stdout io.Writer) error {
	doc, err := readLines(repo, changelogFile)
	if err != nil {
		return err
	}
	start, end, found := findRelease(doc, opts.version)
	if !found {
		return &missingSection{version: opts.version}
	}
	body := unwrap(trimBlank(doc[start+1 : end]))
	// The output is the product of this command, so a failed write must fail it.
	_, err = fmt.Fprintln(stdout, strings.Join(body, "\n"))
	return err
}

// A line that starts one of these cannot continue the paragraph before it.
var (
	// closedBlock is a block that the next line cannot continue either: a
	// heading, a table row, or a rule.
	closedBlock = regexp.MustCompile(`^(#{1,6}( |$)|\||(-{3,}|\*{3,}|_{3,}|={3,})$)`)
	// openBlock is a list item or a quote, whose text may run over several lines.
	openBlock = regexp.MustCompile(`^([-*+]( |$)|[0-9]+[.)]( |$)|>)`)
)

// unwrap joins the lines of each wrapped paragraph into one line.
//
// A fragment wraps its bullets for whoever reads CHANGELOG.md as text, where
// a line break inside a paragraph means nothing. GitHub renders the body of
// a release differently: every line break is kept, so a wrapped bullet would
// be shown as a column of short lines. Blank lines, headings, rules, table
// rows, list items and fenced code keep their own lines.
func unwrap(lines []string) []string {
	out := make([]string, 0, len(lines))
	inFence := false
	open := false // the last line of out is text that the next line may continue
	for _, line := range lines {
		text := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~"):
			inFence = !inFence
			out, open = append(out, line), false
		case inFence || text == "" || closedBlock.MatchString(text):
			out, open = append(out, line), false
		case open && !openBlock.MatchString(text):
			out[len(out)-1] += " " + text
		default:
			out, open = append(out, line), true
		}
	}
	return out
}

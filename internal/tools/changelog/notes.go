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

// A line that starts one of these does not continue the paragraph before it.
var (
	// standaloneBlock is a line that the next one cannot continue either: a
	// heading or a rule.
	standaloneBlock = regexp.MustCompile(`^(#{1,6}( |$)|(-{3,}|\*{3,}|_{3,}|={3,})$)`)
	// blockStart is a list item or a quote, whose text may run over several lines.
	blockStart = regexp.MustCompile(`^([-*+]( |$)|[0-9]+[.)]( |$)|>)`)
	// tableDelimiter is the second row of a table, "--- | :---:", with or
	// without the outer pipes.
	tableDelimiter = regexp.MustCompile(`^\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?$`)
)

// lineKind says how a line relates to its neighbors.
type lineKind int

const (
	// kindStandalone keeps its line and is not continued by the next one: a
	// blank line, a heading, a rule, a table row, fenced code.
	kindStandalone lineKind = iota
	// kindOpening keeps its line and may run over the next ones: a list item
	// or a quote.
	kindOpening
	// kindText continues the line before it, when that line can be continued.
	kindText
)

// fence is the marker that opens a fenced code block.
type fence struct {
	char  byte // a backtick or a tilde
	count int  // zero when no block is open
}

// markdown remembers what the lines read so far have left open.
type markdown struct {
	fence fence // the fenced code block the next line is in
	table bool  // the line before was a row of a table
}

// unwrap joins the lines of each wrapped paragraph into one line.
//
// A fragment wraps its bullets for whoever reads CHANGELOG.md as text, where
// a line break inside a paragraph means nothing. GitHub renders the body of
// a release differently: every line break is kept, so a wrapped bullet would
// be shown as a column of short lines. Blank lines, headings, rules, tables,
// list items and fenced code keep their own lines.
func unwrap(lines []string) []string {
	out := make([]string, 0, len(lines))
	var md markdown
	open := false // the last line of out can be continued by the next one
	for i, line := range lines {
		next := ""
		if i+1 < len(lines) {
			next = strings.TrimSpace(lines[i+1])
		}
		content := strings.TrimSpace(line)
		kind := md.classify(content, next)
		if kind == kindText && open {
			out[len(out)-1] += " " + content
			continue
		}
		out = append(out, line)
		open = kind != kindStandalone
	}
	return out
}

// classify reads one line, without its indentation. It needs the line after
// it too: only the delimiter row below tells the header of a table from text.
func (md *markdown) classify(line, next string) lineKind {
	if md.fenced(line) {
		md.table = false
		return kindStandalone
	}
	md.table = md.tableRow(line, next)
	switch {
	case md.table, line == "", standaloneBlock.MatchString(line):
		return kindStandalone
	case blockStart.MatchString(line):
		return kindOpening
	default:
		return kindText
	}
}

// fenced reports whether a line belongs to a fenced code block: its opening
// marker, its content or its closing marker.
func (md *markdown) fenced(line string) bool {
	marker, rest := fenceMarker(line)
	if md.fence.count > 0 {
		// Only a marker of the same character, at least as long and with
		// nothing after it, closes the block. Anything else is its content,
		// a shorter or a different marker included.
		if marker.char == md.fence.char && marker.count >= md.fence.count && rest == "" {
			md.fence = fence{}
		}
		return true
	}
	// A backtick marker followed by more backticks is inline code.
	if marker.count > 0 && (marker.char == '~' || !strings.Contains(rest, "`")) {
		md.fence = marker
		return true
	}
	return false
}

// fenceMarker returns the marker a line starts with, three or more backticks
// or tildes, and what follows it.
func fenceMarker(line string) (marker fence, rest string) {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return fence{}, line
	}
	rest = strings.TrimLeft(line, line[:1])
	count := len(line) - len(rest)
	if count < 3 {
		return fence{}, line
	}
	return fence{char: line[0], count: count}, strings.TrimSpace(rest)
}

// tableRow reports whether a line is part of a table. A table starts at its
// header, the line above the delimiter row, and runs to the next blank line,
// list item, quote, heading or rule; its rows need no outer pipes.
func (md *markdown) tableRow(line, next string) bool {
	if line == "" || blockStart.MatchString(line) || standaloneBlock.MatchString(line) {
		return false
	}
	return md.table || strings.HasPrefix(line, "|") || isTableDelimiter(line) || isTableDelimiter(next)
}

func isTableDelimiter(line string) bool {
	return strings.Contains(line, "|") && tableDelimiter.MatchString(line)
}

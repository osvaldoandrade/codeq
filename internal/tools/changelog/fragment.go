package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	fragmentsDir    = "changelog.d"
	fragmentsReadme = "README.md"
)

// category is one kind of change. Its fragments form one subsection of a
// release.
type category struct {
	name    string // the prefix of the fragment file name
	heading string // the title of the subsection in CHANGELOG.md
}

// The categories that also go to UPGRADING.md: the first two say what breaks in the
// release, and the third what the next one will change.
const (
	categoryBreaking = "breaking"
	categoryRemoved  = "removed"
	categoryUpcoming = "upcoming"
)

// categories lists the kinds of change in the order of their subsections.
var categories = []category{
	{name: "security", heading: "Security"},
	{name: categoryBreaking, heading: "Breaking changes"},
	{name: "added", heading: "Added"},
	{name: "changed", heading: "Changed"},
	{name: "deprecated", heading: "Deprecated"},
	{name: categoryRemoved, heading: "Removed"},
	{name: "fixed", heading: "Fixed"},
	{name: categoryUpcoming, heading: "Announced for the next release"},
}

// fragmentName matches <category>-<issue>-<slug>.md.
var fragmentName = regexp.MustCompile(`^(` + strings.Join(categoryNames(), "|") + `)-([0-9]+)-[a-z0-9-]+\.md$`)

func categoryNames() []string {
	names := make([]string, len(categories))
	for i, c := range categories {
		names[i] = c.name
	}
	return names
}

// fragment is one file of changelog.d: the bullets that one pull request adds
// to one category of the next release.
type fragment struct {
	file     string
	category string
	issue    int
	lines    []string // the bullets, without the blank lines around them
}

// invalidFragment says what is wrong with one file of changelog.d.
type invalidFragment struct {
	file   string
	reason string
}

func (e *invalidFragment) Error() string { return fragmentsDir + "/" + e.file + ": " + e.reason }

// check validates every fragment and reports all the bad ones together.
func check(repo *os.Root, _ options, stdout io.Writer) error {
	fragments, err := loadFragments(repo)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: %s ok\n", fragmentsDir, countFragments(len(fragments)))
	return nil
}

// countFragments is "1 fragment" or "5 fragments".
func countFragments(n int) string {
	if n == 1 {
		return "1 fragment"
	}
	return strconv.Itoa(n) + " fragments"
}

// loadFragments reads changelog.d, sorted by issue number. When files break
// the rule the error joins one invalidFragment for each of them, so a single
// run names every file to fix.
func loadFragments(repo *os.Root) ([]fragment, error) {
	entries, err := fs.ReadDir(repo.FS(), fragmentsDir)
	if err != nil {
		return nil, err
	}
	var (
		fragments []fragment
		invalid   []error
	)
	for _, entry := range entries {
		name := entry.Name()
		// The convention is described next to the fragments, and editors and
		// file managers leave hidden files behind; neither is a fragment. A
		// hidden markdown file is checked: it is more likely a fragment that
		// would otherwise never be released.
		if name == fragmentsReadme || (strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".md")) {
			continue
		}
		f, err := loadFragment(repo, entry)
		var bad *invalidFragment
		switch {
		case errors.As(err, &bad):
			invalid = append(invalid, bad)
		case err != nil:
			return nil, err
		default:
			fragments = append(fragments, f)
		}
	}
	if len(invalid) > 0 {
		return nil, errors.Join(invalid...)
	}
	slices.SortFunc(fragments, func(a, b fragment) int {
		return cmp.Or(cmp.Compare(a.issue, b.issue), strings.Compare(a.file, b.file))
	})
	return fragments, nil
}

func loadFragment(repo *os.Root, entry fs.DirEntry) (fragment, error) {
	name := entry.Name()
	if !entry.Type().IsRegular() {
		return fragment{}, &invalidFragment{file: name, reason: "is not a regular file"}
	}
	data, err := repo.ReadFile(fragmentsDir + "/" + name)
	if err != nil {
		return fragment{}, err
	}
	return parseFragment(name, string(data))
}

// parseFragment applies the rule every fragment follows: a name that says
// where the bullets go, and nothing but bullets inside.
func parseFragment(name, content string) (fragment, error) {
	match := fragmentName.FindStringSubmatch(name)
	if match == nil {
		return fragment{}, &invalidFragment{file: name, reason: "the name is not <category>-<issue>-<slug>.md, with one of the categories " +
			strings.Join(categoryNames(), ", ") + " and a slug of lowercase letters, digits and dashes"}
	}
	issue, err := strconv.Atoi(match[2])
	if err != nil {
		return fragment{}, &invalidFragment{file: name, reason: "the issue number is out of range"}
	}
	lines, reason := parseBullets(splitLines(content), 1)
	if reason == "" {
		reason = checkLinks(content)
	}
	if reason != "" {
		return fragment{}, &invalidFragment{file: name, reason: reason}
	}
	return fragment{file: name, category: match[1], issue: issue, lines: lines}, nil
}

// parseBullets returns lines without the blank ones around them, or the reason
// they are not a list of bullets. The first problem is enough: one message for
// each bad file. The first line has the given number in its file.
func parseBullets(all []string, number int) (lines []string, reason string) {
	first, last := -1, -1
	for i, line := range all {
		// Trailing spaces go: a line of spaces is a blank line, and none
		// reaches CHANGELOG.md.
		line = strings.TrimRight(line, " \t")
		all[i] = line
		if line == "" {
			continue
		}
		bullet := strings.HasPrefix(line, "- ")
		switch {
		case first < 0 && !bullet:
			return nil, fmt.Sprintf(`line %d does not start a bullet with "- "`, number+i)
		case !bullet && !strings.HasPrefix(line, "  "):
			return nil, fmt.Sprintf(`line %d is neither a bullet ("- " and text) nor its continuation (two spaces and text)`, number+i)
		case first < 0:
			first = i
		}
		last = i
	}
	if first < 0 {
		return nil, "is empty"
	}
	return all[first : last+1], ""
}

var (
	inlineCode = regexp.MustCompile("`[^`]*`")
	linkTarget = regexp.MustCompile(`\]\(([^)\s]*)`)
)

// checkLinks returns the reason a link of a fragment is wrong, or "". The bullets
// are also the text of the release on GitHub, where a link to a file of the
// repository leads nowhere unless it is a whole URL.
func checkLinks(content string) (reason string) {
	for i, line := range splitLines(content) {
		for _, link := range linkTarget.FindAllStringSubmatch(inlineCode.ReplaceAllString(line, ""), -1) {
			if target := link[1]; !strings.HasPrefix(target, "https://") {
				return fmt.Sprintf("line %d links to %q: write the whole URL (https://...), because the release page has no files of the repository", i+1, target)
			}
		}
	}
	return ""
}

// splitLines returns the lines of a document without their line endings, so a
// file saved with CRLF reads like any other.
func splitLines(content string) []string {
	return strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
}

// isBlank reports whether a line has nothing but spaces.
func isBlank(line string) bool { return strings.TrimSpace(line) == "" }

// bulletsOf returns the bullets of one category, in the order of fragments.
func bulletsOf(fragments []fragment, name string) []string {
	var bullets []string
	for _, f := range fragments {
		if f.category == name {
			bullets = append(bullets, f.lines...)
		}
	}
	return bullets
}

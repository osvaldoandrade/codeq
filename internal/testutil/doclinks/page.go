package doclinks

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// link is a link as it is written in a file.
type link struct {
	line   int
	target string
}

// page is a document that has links and can be linked to.
type page struct {
	links   []link
	anchors map[string]bool
}

// within matches what stands before a block in a quotation or in a list.
const within = `^[ \t>]*(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?`

// The parts of Markdown that have to do with links. Code has none, so it is blanked
// before they are looked for.
var (
	// fence matches a line with the marks around a block of code.
	fence = regexp.MustCompile(within + "(`{3,}|~{3,})(.*)")
	// comment matches what a browser does not show.
	comment = regexp.MustCompile(`(?s)<!--.*?-->`)
	// codeSpan matches code within a paragraph, so it does not cross a blank line.
	codeSpan = regexp.MustCompile("``(?:[^\n]|\n[^\n])+?``|`(?:[^`\n]|\n[^`\n])+`")
	// inlineLink matches the end of [text](target) and of ![text](target).
	inlineLink = regexp.MustCompile(`\]\([ \t]*(<[^<>\n]*>|(?:[^\s()]|\([^\s()]*\))+)`)
	// definition matches the line [label]: target. The label of a footnote starts
	// with a ^.
	definition = regexp.MustCompile(`(?m)^ {0,3}\[[^\]^\n][^\]\n]*\]:[ \t]*(\S+)`)

	// A heading has #s before it and maybe after it, or a line of = or - below it.
	heading   = regexp.MustCompile(within + `#{1,6}[ \t]+(.*)`)
	closing   = regexp.MustCompile(`(?:^|[ \t]+)#+$`)
	underline = regexp.MustCompile(`^ {0,3}(?:=+|-+)$`)
)

// parseMarkdown reads a document as GitHub shows it.
func parseMarkdown(text string) page {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = comment.ReplaceAllStringFunc(withoutBlocks(text), blank)
	p := page{anchors: anchorsOf(headings(text))}
	text = codeSpan.ReplaceAllStringFunc(text, blank)
	p.collect(text, inlineLink)
	p.collect(text, definition)
	p.readTags(text)
	return p
}

// The parts of HTML that have to do with links, in an HTML file or in Markdown.
var (
	tag        = regexp.MustCompile(`</?[a-zA-Z][^<>]*>`)
	reference  = regexp.MustCompile(`(?i)\s(?:href|src)\s*=\s*["']([^"']+)["']`)
	identifier = regexp.MustCompile(`(?i)\sid\s*=\s*["']([^"']+)["']`)
)

func parseHTML(text string) page {
	p := page{anchors: make(map[string]bool)}
	p.readTags(comment.ReplaceAllStringFunc(text, blank))
	return p
}

// collect adds the links that are the first group of pattern in text.
func (p *page) collect(text string, pattern *regexp.Regexp) {
	for _, at := range pattern.FindAllStringSubmatchIndex(text, -1) {
		p.links = append(p.links, link{line: lineAt(text, at[2]), target: strings.Trim(text[at[2]:at[3]], "<>")})
	}
}

// readTags adds what the HTML tags of text link to and the anchors they set.
func (p *page) readTags(text string) {
	for _, at := range tag.FindAllStringIndex(text, -1) {
		element := text[at[0]:at[1]]
		for _, to := range reference.FindAllStringSubmatch(element, -1) {
			p.links = append(p.links, link{line: lineAt(text, at[0]), target: html.UnescapeString(to[1])})
		}
		for _, id := range identifier.FindAllStringSubmatch(element, -1) {
			p.anchors[id[1]] = true
		}
	}
}

// blank replaces a text by spaces and keeps its lines.
func blank(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		return ' '
	}, text)
}

// withoutBlocks blanks the blocks of code between two fences.
func withoutBlocks(text string) string {
	all := strings.SplitAfter(text, "\n")
	open := "" // the marks that began the block this line is in
	for i, line := range all {
		marks, rest := "", ""
		if found := fence.FindStringSubmatch(line); found != nil {
			marks, rest = found[1], strings.TrimSpace(found[2])
		}
		switch {
		case open == "" && (marks == "" || strings.Contains(rest, "`")):
			continue
		case open == "":
			open = marks
		case strings.HasPrefix(marks, open) && rest == "":
			open = ""
		}
		all[i] = blank(line)
	}
	return strings.Join(all, "")
}

// headings returns the headings of a document as they are written. Its blocks of
// code have to be blank.
func headings(text string) []string {
	var found []string
	last := ""
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, " \t\n")
		switch title := heading.FindStringSubmatch(line); {
		case title != nil:
			found = append(found, closing.ReplaceAllString(title[1], ""))
			line = ""
		case last != "" && underline.MatchString(line):
			found = append(found, last)
			line = ""
		}
		last = line
	}
	return found
}

// anchorsOf returns the anchors that GitHub gives to the headings of a document. One
// with the text of an earlier heading gets a number.
func anchorsOf(headings []string) map[string]bool {
	anchors := make(map[string]bool)
	times := make(map[string]int)
	for _, title := range headings {
		id := anchor(title)
		n := times[id]
		times[id]++
		if n > 0 {
			id += "-" + strconv.Itoa(n)
		}
		anchors[id] = true
	}
	return anchors
}

// anchor returns the anchor of a heading: the text that shows, in lower case,
// without punctuation and with a dash for each space.
func anchor(title string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == ' ':
			return '-'
		case r == '-', unicode.In(r, unicode.L, unicode.M, unicode.Nd, unicode.Pc):
			return unicode.ToLower(r)
		default:
			return -1
		}
	}, shown(strings.TrimSpace(title)))
}

// The marks of a heading that do not show. Asterisks are not among them, because
// they are punctuation.
var (
	image    = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	linked   = regexp.MustCompile(`\[([^\]]*)\](?:\([^)]*\)|\[[^\]]*\])`)
	emphasis = regexp.MustCompile(`(^|[^\pL\pN_])_+([^\s_](?:.*?[^\s_])??)_+($|[^\pL\pN_])`)
)

// shown returns the text of a heading that a reader sees. Code shows as it is
// written.
func shown(title string) string {
	title = image.ReplaceAllString(title, "")
	title = linked.ReplaceAllString(title, "$1")
	var b strings.Builder
	for {
		at := codeSpan.FindStringIndex(title)
		if at == nil {
			break
		}
		b.WriteString(withoutMarks(title[:at[0]]))
		b.WriteString(strings.Trim(title[at[0]:at[1]], "`"))
		title = title[at[1]:]
	}
	b.WriteString(withoutMarks(title))
	return b.String()
}

func withoutMarks(text string) string {
	text = tag.ReplaceAllString(text, "")
	text = emphasis.ReplaceAllString(text, "$1$2$3")
	return html.UnescapeString(text)
}

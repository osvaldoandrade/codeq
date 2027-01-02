// Package doclinks finds the links between the files of the repository that lead
// nowhere, because a file was moved or deleted or a heading got another text. It
// reads files and nothing else: a link to another site is not checked.
package doclinks

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Broken returns the links of the repository with the root repo that lead nowhere,
// each with its file and line and with the reason. It follows two kinds of links:
//
//   - the relative links of Markdown and HTML files, as GitHub does;
//   - the whole URLs of files on the main branch, in every file but the Go tests.
//     The changelog, the messages of the server and the landing page use them,
//     because they are read where the other files of the repository are not.
func Broken(repo fs.FS) ([]string, error) {
	c, err := read(repo)
	if err != nil {
		return nil, err
	}
	var broken []string
	follow := func(file string, links []link, reason func(from, target string) string) {
		for _, l := range links {
			if why := reason(file, l.target); why != "" {
				broken = append(broken, fmt.Sprintf("%s:%d: %s: %s", file, l.line, l.target, why))
			}
		}
	}
	for _, file := range c.files {
		if isPage(file) {
			follow(file, c.page(file).links, c.followRelative)
		}
		if !strings.HasSuffix(file, "_test.go") {
			follow(file, wholeURLs(c.text[file]), c.followWhole)
		}
	}
	return broken, nil
}

// checkout is what the repository holds, by paths from its root. Paths are
// compared exactly, as GitHub and Linux do, whatever the file system of this
// machine makes of upper and lower case.
type checkout struct {
	files       []string // sorted
	text        map[string]string
	directories map[string]bool
	pages       map[string]page
}

// read reads the files of repo. The text of a binary file is empty.
func read(repo fs.FS) (*checkout, error) {
	c := &checkout{text: make(map[string]string), directories: make(map[string]bool), pages: make(map[string]page)}
	err := fs.WalkDir(repo, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			if isLocal(name) {
				return fs.SkipDir
			}
			c.directories[name] = true
			return nil
		}
		var data []byte
		if err == nil {
			data, err = fs.ReadFile(repo, name)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil // a temporary file of something that runs at the same time
		}
		if err != nil {
			return err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			data = nil
		}
		c.files = append(c.files, name)
		c.text[name] = string(data)
		return nil
	})
	return c, err
}

// isLocal reports whether a directory belongs to this machine and not to the
// repository: the output of builds and package managers, and what tools hide, such
// as the other checkouts below .claude.
func isLocal(directory string) bool {
	switch directory {
	case ".", ".github":
		return false
	case "bin", "target", "tmp":
		return true
	default:
		name := path.Base(directory)
		return name == "node_modules" || name == "vendor" || strings.HasPrefix(name, ".")
	}
}

// landingPage is published by GitHub Pages without the rest of the repository.
const landingPage = "index.html"

// isPage reports whether links can be followed from a file and to a place in it.
func isPage(file string) bool { return isMarkdown(file) || strings.HasSuffix(file, ".html") }

func isMarkdown(file string) bool { return strings.HasSuffix(file, ".md") }

// page returns what a page links to and what can be linked to in it.
func (c *checkout) page(file string) page {
	p, ok := c.pages[file]
	if !ok {
		if isMarkdown(file) {
			p = parseMarkdown(c.text[file])
		} else {
			p = parseHTML(c.text[file])
		}
		c.pages[file] = p
	}
	return p
}

// elsewhere matches the links that are not relative.
var elsewhere = regexp.MustCompile(`^(?:[a-zA-Z][a-zA-Z0-9+.-]*:|//)`)

// followRelative returns why a link of the page from leads nowhere, or "".
func (c *checkout) followRelative(from, target string) string {
	if elsewhere.MatchString(target) {
		return ""
	}
	name, fragment := split(target)
	switch {
	case name == "":
		name = from
	case from == landingPage:
		return "write the whole URL (https://...), because GitHub Pages has no other file of the repository"
	case strings.HasPrefix(name, "/"):
		// GitHub starts at the root of the repository.
		name = strings.TrimLeft(name, "/")
	default:
		name = path.Join(path.Dir(from), name)
	}
	return c.find(name, fragment)
}

// onMain matches the address of a file on the main branch. It ends where an address
// in a sentence, in quotes or in brackets does.
var onMain = regexp.MustCompile(`https://(?:github\.com/osvaldoandrade/codeq/(?:blob|tree|raw)|raw\.githubusercontent\.com/osvaldoandrade/codeq)/main([/#?][^\s"'<>()\[\]\\` + "`" + `]*)?`)

// wholeURLs returns the addresses of files on the main branch in a text.
func wholeURLs(text string) []link {
	found := onMain.FindAllStringIndex(text, -1)
	links := make([]link, len(found))
	for i, at := range found {
		// The full stop after an address belongs to the sentence.
		links[i] = link{line: lineAt(text, at[0]), target: strings.TrimRight(text[at[0]:at[1]], ".,;:!?")}
	}
	return links
}

// followWhole returns why the address of a file on the main branch leads nowhere,
// or "".
func (c *checkout) followWhole(_, target string) string {
	name, fragment := split(onMain.FindStringSubmatch(target)[1])
	return c.find(strings.TrimLeft(name, "/"), fragment)
}

// split returns the path of a link and the anchor after it, both decoded.
func split(target string) (name, fragment string) {
	name, fragment, _ = strings.Cut(target, "#")
	name, _, _ = strings.Cut(name, "?")
	return decode(name), decode(fragment)
}

func decode(s string) string {
	if decoded, err := url.PathUnescape(s); err == nil {
		return decoded
	}
	return s
}

// find returns why the repository has nothing at a path and an anchor, or "".
func (c *checkout) find(name, fragment string) string {
	name = path.Clean(name)
	if c.directories[name] {
		if fragment == "" {
			return ""
		}
		// GitHub shows it below the files of the directory.
		name = path.Join(name, "README.md")
	}
	text, ok := c.text[name]
	switch {
	case !ok:
		return "there is no " + name + " in the repository"
	case fragment == "":
		return ""
	case isPage(name) && !c.page(name).anchors[fragment]:
		return name + " has no heading with this anchor"
	case !isPage(name) && !hasLines(text, fragment):
		return name + " has no such line"
	default:
		return ""
	}
}

// lines matches the anchor of a line of a source file, or of several.
var lines = regexp.MustCompile(`^L[0-9]+(?:C[0-9]+)?(?:-L[0-9]+(?:C[0-9]+)?)?$`)

func hasLines(text, fragment string) bool {
	if !lines.MatchString(fragment) {
		return false
	}
	last, _, _ := strings.Cut(fragment[strings.LastIndexByte(fragment, 'L')+1:], "C")
	n, err := strconv.Atoi(last)
	return err == nil && n > 0 && n <= strings.Count(strings.TrimSuffix(text, "\n"), "\n")+1
}

func lineAt(text string, offset int) int { return 1 + strings.Count(text[:offset], "\n") }

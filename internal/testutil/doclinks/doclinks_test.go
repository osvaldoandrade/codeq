package doclinks

import (
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// TestLinksOfTheRepository holds the documents, the landing page and the addresses
// in the source to the files and headings that exist.
func TestLinksOfTheRepository(t *testing.T) {
	repo := os.DirFS(shipped.Path())
	if _, err := fs.Stat(repo, landingPage); err != nil {
		t.Fatal(err)
	}
	broken, err := Broken(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range broken {
		t.Error(b)
	}
}

// TestTheGoCodeOfTheReadme holds the Go code in the README to the files that it is taken
// from, which are compiled with the tests.
func TestTheGoCodeOfTheReadme(t *testing.T) {
	indentation := regexp.MustCompile(`(?m)^\t+`) // a part of a program has less of it in the README
	for heading, file := range map[string]string{
		"### Create tasks": "examples/producer/main.go", "### Publish messages": "examples/fanout/main.go",
		"### Run tasks": "examples/worker/main.go", "### Administer a server": "examples/admin/main.go",
	} {
		source, err := os.ReadFile(shipped.Path(file))
		if err != nil {
			t.Fatal(err)
		}
		program := indentation.ReplaceAllString(string(source), "")
		for _, code := range shipped.Blocks(t, shipped.Path("README.md"), heading, "go") {
			if !strings.Contains(program, indentation.ReplaceAllString(code, "")) {
				t.Errorf("README.md has this under %q, and %s has not:\n%s", heading, file, code)
			}
		}
	}
}

// repository returns a repository with some documents, a source file and what a
// developer has next to them, plus the given files.
func repository(files map[string]string) fs.FS {
	repo := fstest.MapFS{}
	for name, text := range map[string]string{
		"README.md":                  "# codeQ\n\n## Quick start\n\n## Quick start\n",
		"index.html":                 `<h2 id="install">Install</h2>`,
		"docs/limits.md":             "# Limits\n\n## The body, in bytes\n",
		"docs/adr/README.md":         "# Decisions\n",
		"docs/two words.md":          "",
		"docs/Name.md":               "",
		"pkg/api/task.proto":         "one\ntwo\nthree\n",
		".github/pull_request.md":    "",
		".claude/other/README.md":    "[gone](gone.md)",
		"node_modules/dep/README.md": "[gone](gone.md)",
		"target/doc/index.html":      `<a href="gone.html">gone</a>`,
		"bin/tools/README.md":        "[gone](gone.md)",
		"image.png":                  "\x00https://github.com/osvaldoandrade/codeq/blob/main/gone.md",
	} {
		repo[name] = &fstest.MapFile{Data: []byte(text)}
	}
	for name, text := range files {
		repo[name] = &fstest.MapFile{Data: []byte(text)}
	}
	return repo
}

func TestLinksThatLeadSomewhere(t *testing.T) {
	const main = "https://github.com/osvaldoandrade/codeq/blob/main/"
	broken, err := Broken(repository(map[string]string{
		"docs/links.md": `
[up](../README.md), [an anchor](limits.md#the-body-in-bytes "with a title"), [the
second](../README.md#quick-start-1) of two, [here](#links), [a directory](adr),
[its README](adr#decisions), [the root](/pkg/api/task.proto#L2-L3), [one line](../pkg/api/task.proto#L3),
[encoded](two%20words.md), [brackets](<two words.md>), [an id](../index.html#install),
[![an image](../image.png)](limits.md), <img src="../image.png">, [reference][label].

[label]: limits.md
[^1]: gone.md is no link, and neither is [mail](mailto:nobody@example.com).

# Links

Another site is not checked: [one](https://example.com/gone.md), [two](//example.com/gone).
`,
		"docs/code.md": "Not a link: `[a](gone.md)`, ``[b`](gone.md)`` and <!-- [c](gone.md) -->.\n" +
			"\n```\n[d](gone.md)\n```\n\n````markdown\n```\n[e](gone.md)\n```\n[f](gone.md)\n````\n" +
			"\n1. ~~~text\n   [g](gone.md)\n   ~~~\n\n[a link](limits.md) after them\n",
		"index.html": `<a href="#install">here</a> <p id="install"> <a href='` + main + `README.md#quick-start'>docs</a>`,
		"changelog.d/added-1-links.md": "- See " + main + "docs/limits.md#the-body-in-bytes. Or [this](" + main + "docs)\n" +
			"  and `" + main + "docs/...`, https://raw.githubusercontent.com/osvaldoandrade/codeq/main/README.md\n" +
			"  and https://github.com/osvaldoandrade/codeq/tree/main.\n",
		"pkg/message.go":      `const page = "see README.md (` + main + `README.md)"`,
		"pkg/message_test.go": `const page = "` + main + `gone.md"`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range broken {
		t.Error(b)
	}
}

func TestLinksThatLeadNowhere(t *testing.T) {
	const main = "https://github.com/osvaldoandrade/codeq/blob/main/"
	for name, tc := range map[string]struct {
		file, text string
		want       string // without the name of the file
	}{
		"a file that is gone":       {"docs/a.md", "a\n\n[b\nc](gone.md)", "4: gone.md: there is no docs/gone.md in the repository"},
		"a file outside":            {"docs/a.md", "[b](../../c.md)", "1: ../../c.md: there is no ../c.md in the repository"},
		"a file of this machine":    {"docs/a.md", "[b](../bin/tools/README.md)", "1: ../bin/tools/README.md: there is no bin/tools/README.md in the repository"},
		"upper case":                {"docs/a.md", "[b](name.md)", "1: name.md: there is no docs/name.md in the repository"},
		"an image":                  {"docs/a.md", "![b](c.png)", "1: c.png: there is no docs/c.png in the repository"},
		"a reference":               {"docs/a.md", "[b][c]\n\n[c]: d.md", "3: d.md: there is no docs/d.md in the repository"},
		"a tag":                     {"docs/a.md", "\n<a href=\"b.md\">c</a>", "2: b.md: there is no docs/b.md in the repository"},
		"after a block of code":     {"docs/a.md", "```\n````\n[b](c.md)", "3: c.md: there is no docs/c.md in the repository"},
		"a heading that is gone":    {"docs/a.md", "[b](limits.md#gone)", "1: limits.md#gone: docs/limits.md has no heading with this anchor"},
		"a heading of its own":      {"docs/a.md", "# A\n[b](#c)", "2: #c: docs/a.md has no heading with this anchor"},
		"a heading in code":         {"docs/a.md", "[b](#c)\n```\n# C\n```", "1: #c: docs/a.md has no heading with this anchor"},
		"a third heading":           {"docs/a.md", "[b](../README.md#quick-start-2)", "1: ../README.md#quick-start-2: README.md has no heading with this anchor"},
		"a heading of no README":    {"docs/a.md", "[b](../pkg#c)", "1: ../pkg#c: there is no pkg/README.md in the repository"},
		"a line":                    {"docs/a.md", "[b](../pkg/api/task.proto#L2-L4)", "1: ../pkg/api/task.proto#L2-L4: pkg/api/task.proto has no such line"},
		"a heading of a source":     {"docs/a.md", "[b](../pkg/api/task.proto#one)", "1: ../pkg/api/task.proto#one: pkg/api/task.proto has no such line"},
		"a whole URL":               {"changelog.d/a.md", "- b\n  ([c](" + main + "docs/d.md))", "2: " + main + "docs/d.md: there is no docs/d.md in the repository"},
		"a whole URL with a stop":   {"CHANGELOG.md", "See " + main + "docs/limits.md#gone.", "1: " + main + "docs/limits.md#gone: docs/limits.md has no heading with this anchor"},
		"a whole URL in the source": {"pkg/a.go", "// See\nconst b = \"(" + main + "c.md)\"", "2: " + main + "c.md: there is no c.md in the repository"},
		"a file from the landing page": {
			landingPage, `<a href="README.md">a</a>`,
			"1: README.md: write the whole URL (https://...), because GitHub Pages has no other file of the repository",
		},
		"an id of the landing page": {landingPage, "\n<a href='#b'>c</a>", "2: #b: index.html has no heading with this anchor"},
	} {
		t.Run(name, func(t *testing.T) {
			broken, err := Broken(repository(map[string]string{tc.file: tc.text}))
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{tc.file + ":" + tc.want}; !slices.Equal(broken, want) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(broken, "\n"), want[0])
			}
		})
	}
}

// TestAnchors has what GitHub makes of these headings.
func TestAnchors(t *testing.T) {
	const document = `# Limits
## Data-volume admission (` + "`storage_capacity`" + `)
## HTTP + gRPC / Raft, v0.7.0
## Two  spaces
## Same
## Same
Same
----
## An _emphasized_ and **bold** and *other* word, snake_case_name
## A [link](docs/limits.md) and [` + "`code`" + `](x.md#y) in it
## ![icon](docs/icon.png) After an image
## <kbd>Ctrl</kbd> & AT&amp;T <3
## Größe — ÄÖ naïve 1²
## What about "quotes", 'these' and ` + "`a*b_c`" + `?
## C# ##
> ## In a quotation

- ## In a list
##
#hashtag
`
	want := []string{
		"limits", "data-volume-admission-storage_capacity", "http--grpc--raft-v070", "two--spaces",
		"same", "same-1", "same-2", "an-emphasized-and-bold-and-other-word-snake_case_name",
		"a-link-and-code-in-it", "-after-an-image", "ctrl--att-3", "größe--äö-naïve-1",
		"what-about-quotes-these-and-ab_c", "c", "in-a-quotation", "in-a-list",
	}
	got := parseMarkdown(document).anchors
	for _, id := range want {
		if !got[id] {
			t.Errorf("no anchor %q", id)
		}
		delete(got, id)
	}
	for id := range got {
		t.Errorf("anchor %q, which GitHub does not make", id)
	}
}

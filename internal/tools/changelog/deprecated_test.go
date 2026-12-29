package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	packagesDir = "pkg"
	apiFile     = "api/openapi/codeq.v1.yaml"
)

// A program or a client loses something only in a major release, and hears of it from a
// minor release before (docs/compatibility.md). So whatever a comment under pkg/ or the
// OpenAPI document calls deprecated says since when, and the changelog names it.
func TestWhatIsDeprecatedIsAnnounced(t *testing.T) {
	t.Parallel()
	for _, wrong := range silentlyDeprecated(t, filepath.Join("..", "..", "..")) {
		t.Error(wrong)
	}
}

// deprecation is something that a comment or the OpenAPI document calls deprecated.
type deprecation struct {
	where string
	names []string // as the changelog has to write them
	text  string   // the comment or the description, in one line
}

// sinceRelease finds the release in a text: a minor one, because no other deprecates
// something, and a later one than v1.0.0, which has nothing that is deprecated.
var sinceRelease = regexp.MustCompile(`Deprecated: since v([1-9][0-9]*\.[1-9][0-9]*\.0)\b`)

// silentlyDeprecated returns what is wrong with the deprecations of a repository, one
// line for each.
func silentlyDeprecated(t *testing.T, dir string) []string {
	t.Helper()
	repo, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	fragments, err := loadFragments(repo)
	if err != nil {
		t.Fatal(err)
	}
	doc := splitLines(readFile(t, dir, changelogFile))
	var document any
	if err := yaml.Unmarshal([]byte(readFile(t, dir, apiFile)), &document); err != nil {
		t.Fatalf("%s: %v", apiFile, err)
	}
	var wrong []string
	for _, d := range append(deprecatedInGo(t, dir), deprecatedInAPI(document)...) {
		since := sinceRelease.FindStringSubmatch(d.text)
		switch {
		case len(d.names) == 0:
			wrong = append(wrong, d.where+": this comment is not right above a declaration, so no tool shows it")
		case since == nil:
			wrong = append(wrong, fmt.Sprintf(`%s: %s does not say since which minor release: write "Deprecated: since v1.2.0, use ..."`, d.where, d.names[0]))
		default:
			said := deprecatedBy(doc, fragments, since[1])
			for _, name := range d.names {
				if !strings.Contains(said, "`"+name+"`") {
					wrong = append(wrong, fmt.Sprintf("%s: nothing under \"Deprecated\" of v%s names `%s`: add %s/deprecated-<issue>-<slug>.md", d.where, since[1], name, fragmentsDir))
				}
			}
		}
	}
	return wrong
}

// deprecatedBy returns what a release and its candidates have under "Deprecated" in
// CHANGELOG.md, and until the release is out the fragments of that kind.
func deprecatedBy(doc []string, fragments []fragment, version string) string {
	var said []string
	section, heading := "", ""
	for _, line := range doc {
		if match := releaseHeading.FindStringSubmatch(line); match != nil {
			section, heading = match[1], ""
		} else if title, ok := strings.CutPrefix(line, "### "); ok {
			heading = title
		} else if of, _, _ := strings.Cut(section, "-"); of == version && heading == "Deprecated" {
			said = append(said, line)
		}
	}
	if _, _, out := findRelease(doc, version); !out {
		said = append(said, bulletsOf(fragments, "deprecated")...)
	}
	return oneLine(said)
}

// deprecatedInGo reads the comments of the packages. Those of generated files come from
// the generators.
func deprecatedInGo(t *testing.T, dir string) []deprecation {
	t.Helper()
	var found []deprecation
	files := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(dir, packagesDir), func(path string, _ fs.DirEntry, err error) error {
		if err != nil || filepath.Ext(path) != ".go" {
			return err
		}
		file, err := parser.ParseFile(files, path, nil, parser.ParseComments)
		if err != nil || ast.IsGenerated(file) {
			return err
		}
		folder, err := filepath.Rel(dir, filepath.Dir(path))
		if err != nil {
			return err
		}
		names := declaredIn(file, filepath.ToSlash(folder))
		for _, comment := range file.Comments {
			if strings.Contains("\n"+comment.Text(), "\nDeprecated:") {
				at := files.Position(comment.Pos())
				found = append(found, deprecation{
					where: fmt.Sprintf("%s/%s:%d", filepath.ToSlash(folder), filepath.Base(path), at.Line),
					names: names[comment],
					text:  oneLine(splitLines(comment.Text())),
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// declaredIn returns what the comments of a file are about, as a program writes it:
// client.New, client.Config or client.Config.Timeout. A package goes by its folder.
func declaredIn(file *ast.File, folder string) map[*ast.CommentGroup][]string {
	about := map[*ast.CommentGroup][]string{file.Doc: {folder}}
	add := func(comment *ast.CommentGroup, of string, names ...*ast.Ident) {
		for _, name := range names {
			about[comment] = append(about[comment], of+"."+name.Name)
		}
	}
	for _, declaration := range file.Decls {
		of := file.Name.Name
		switch d := declaration.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil {
				of += "." + strings.TrimPrefix(types.ExprString(d.Recv.List[0].Type), "*")
			}
			add(d.Doc, of, d.Name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.ValueSpec:
					add(d.Doc, of, s.Names...)
					add(s.Doc, of, s.Names...)
				case *ast.TypeSpec:
					add(d.Doc, of, s.Name)
					add(s.Doc, of, s.Name)
					ast.Inspect(s.Type, func(n ast.Node) bool {
						if field, ok := n.(*ast.Field); ok {
							add(field.Doc, of+"."+s.Name.Name, field.Names...)
						}
						return true
					})
				}
			}
		}
	}
	return about
}

// deprecatedInAPI looks through a part of the OpenAPI document. at has the names on the
// way to it.
func deprecatedInAPI(part any, at ...string) []deprecation {
	var found []deprecation
	switch part := part.(type) {
	case []any:
		for _, item := range part {
			found = append(found, deprecatedInAPI(item, at...)...)
		}
	case map[string]any:
		if part["deprecated"] == true {
			name := at[len(at)-1]
			parameter, named := part["name"].(string)
			switch {
			case at[0] == "paths" && len(at) == 3:
				name = strings.ToUpper(name) + " " + at[1]
			case at[0] == "webhooks" && len(at) == 3:
				name = at[1]
			case named:
				name = parameter
			}
			description, _ := part["description"].(string)
			found = append(found, deprecation{where: apiFile + ": " + strings.Join(at, " "), names: []string{name}, text: oneLine(splitLines(description))})
		}
		for _, name := range slices.Sorted(maps.Keys(part)) {
			found = append(found, deprecatedInAPI(part[name], slices.Concat(at, []string{name})...)...)
		}
	}
	return found
}

// newRepoWith returns a repository with a changelog, an OpenAPI document and a package
// with one file. The fragment is about the next release, v1.3.0.
func newRepoWith(t *testing.T, fragment, code, api string) string {
	t.Helper()
	dir := newRepo(t, map[string]string{"deprecated-1-next.md": "- " + quoted(fragment) + "\n"})
	writeFile(t, dir, changelogFile, changelogIntro+quoted(`
## [1.2.0] - 2027-03-01

### Changed

- 'client.Changed' is faster.

### Deprecated

- 'client.Past' and 'client.PastToo'.

## [1.2.0-rc.1] - 2027-02-20

### Deprecated

- 'client.Tried'.
`))
	for _, folder := range []string{packagesDir + "/client", filepath.Dir(filepath.FromSlash(apiFile))} {
		if err := os.MkdirAll(filepath.Join(dir, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, packagesDir+"/client/client.go", code)
	writeFile(t, dir, apiFile, api)
	return dir
}

// quoted writes the names in a text as Markdown does.
func quoted(text string) string { return strings.ReplaceAll(text, "'", "`") }

func TestDeprecatedInGo(t *testing.T) {
	t.Parallel()
	const (
		noRelease = "does not say since which minor release"
		named     = "'client.Old', 'client.Client.Stop', 'client.Session', 'client.Config.Pause', 'client.A', 'client.B', 'client.C' and 'pkg/client'."
	)
	for name, tc := range map[string]struct{ code, want string }{
		"nothing":                    {"// New is new.\nfunc New() {}", ""},
		"a function":                 {"// Old is old.\n//\n// Deprecated: since v1.3.0, use New.\nfunc Old() {}", ""},
		"a method":                   {"// Deprecated: since v1.3.0, use Close.\nfunc (c *Client) Stop() {}", ""},
		"a type":                     {"// Deprecated: since v1.3.0, use Client.\ntype Session struct{}", ""},
		"a field":                    {"type Config struct {\n\t// Deprecated: since v1.3.0, nothing reads it.\n\tPause int\n}", ""},
		"all of a group":             {"// Deprecated: since\n// v1.3.0, use C.\nconst (\n\tA = 1\n\tB = 2\n)", ""},
		"one of a group":             {"var (\n\t// Deprecated: since v1.3.0, use D.\n\tC = 1\n\tD = 2\n)", ""},
		"a package":                  {"// Package client is old.\n//\n// Deprecated: since v1.3.0, use another.\npackage client", ""},
		"in a release":               {"// Deprecated: since v1.2.0, use New.\nfunc Past() {}", ""},
		"in a candidate":             {"// Deprecated: since v1.2.0, use New.\nfunc Tried() {}", ""},
		"in a generated file":        {"// Code generated by hand. DO NOT EDIT.\n\npackage client\n\n// Deprecated: use New.\nfunc Old() {}", ""},
		"without a release":          {"// Deprecated: use New.\nfunc Old() {}", "client.go:3: client.Old " + noRelease},
		"in a patch release":         {"// Deprecated: since v1.2.1, use New.\nfunc Old() {}", noRelease},
		"in v1.0.0":                  {"// Deprecated: since v1.0.0, use New.\nfunc Old() {}", noRelease},
		"without an entry":           {"// Deprecated: since v1.3.0, use New.\nfunc Silent() {}", "of v1.3.0 names 'client.Silent'"},
		"a namesake":                 {"type Other struct {\n\t// Deprecated: since v1.3.0, nothing reads it.\n\tPause int\n}", "names 'client.Other.Pause'"},
		"one of two is not named":    {"// Deprecated: since v1.3.0, use C.\nconst A, Z = 1, 2", "names 'client.Z'"},
		"in a release before":        {"// Deprecated: since v1.2.0, use New.\nfunc Old() {}", "of v1.2.0 names 'client.Old'"},
		"under another heading":      {"// Deprecated: since v1.2.0, use New.\nfunc Changed() {}", "names 'client.Changed'"},
		"where no tool looks for it": {"type Config struct {\n\tPause int // Deprecated: since v1.3.0, nothing reads it.\n}", "client.go:4: this comment is not right above a declaration"},
	} {
		if !strings.Contains(tc.code, "package client") {
			tc.code = "package client\n\n" + tc.code
		}
		got := silentlyDeprecated(t, newRepoWith(t, named, tc.code+"\n", smallAPIWithout))
		if tc.want == "" && len(got) > 0 || tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], quoted(tc.want))) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// smallAPIWithout is a document with nothing in it that is deprecated.
const smallAPIWithout = "openapi: 3.1.0\n"

func TestDeprecatedInTheAPI(t *testing.T) {
	t.Parallel()
	var undated, silent, names []string
	for _, of := range []struct{ place, name string }{ // in the order of the document
		{"components schemas Job properties number", "number"},
		{"paths /v1/codeq/jobs get parameters", "page"},
		{"paths /v1/codeq/jobs post requestBody content application/json schema properties urgent", "urgent"},
		{"paths /v1/codeq/jobs put", "PUT /v1/codeq/jobs"},
		{"paths /v1/codeq/old get", "GET /v1/codeq/old"},
		{"webhooks job.over post", "job.over"},
	} {
		undated = append(undated, fmt.Sprintf(`%s: %s: %s does not say since which minor release: write "Deprecated: since v1.2.0, use ..."`, apiFile, of.place, of.name))
		silent = append(silent, quoted(fmt.Sprintf(`%s: %s: nothing under "Deprecated" of v1.3.0 names '%s': add changelog.d/deprecated-<issue>-<slug>.md`, apiFile, of.place, of.name)))
		names = append(names, "'"+of.name+"'")
	}
	dated := strings.ReplaceAll(smallAPI, "deprecated: true", `description: "Deprecated: since v1.3.0, use another.", deprecated: true`)
	for name, tc := range map[string]struct {
		api, fragment string
		want          []string
	}{
		"without a release": {smallAPI, strings.Join(names, " "), undated},
		"without an entry":  {dated, "'GET /v1/codeq/jobs' and 'PUT /v1/codeq/jobs/{id}'", silent},
		"announced":         {dated, strings.Join(names, " "), nil},
	} {
		if got := silentlyDeprecated(t, newRepoWith(t, tc.fragment, "package client\n", tc.api)); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

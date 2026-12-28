package main

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// The checklist for 1.0.0 names the tests and the jobs of CI that show that a
// criterion holds. One that gets another name, or goes, takes its evidence along.
func TestEvidenceOfTheChecklistIsThere(t *testing.T) {
	t.Parallel()
	checklist, err := os.ReadFile(shipped.Path("docs", "release-1.0-checklist.md"))
	if err != nil {
		t.Fatal(err)
	}
	named := func(pattern string) map[string]bool {
		names := map[string]bool{}
		for _, match := range regexp.MustCompile(pattern).FindAllSubmatch(checklist, -1) {
			names[string(match[1])] = true
		}
		return names
	}

	tests := named("`(Test\\w+)`")
	if len(tests) < 10 {
		t.Errorf("the checklist names %d tests", len(tests))
	}
	root := os.DirFS(shipped.Path())
	for _, dir := range []string{"internal", "pkg"} {
		err := fs.WalkDir(root, dir, func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			code, err := fs.ReadFile(root, path)
			for name := range tests {
				if strings.Contains(string(code), "\nfunc "+name+"(") {
					delete(tests, name)
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for name := range tests {
		t.Errorf("there is no %s", name)
	}

	jobs := named("job `([^`]+)`")
	if len(jobs) < 4 {
		t.Errorf("the checklist names %d jobs", len(jobs))
	}
	for _, j := range readWorkflow(t, workflowsDir, ciWorkflow).Jobs {
		delete(jobs, j.Name)
	}
	for name := range jobs {
		t.Errorf("CI has no job %s", name)
	}
}

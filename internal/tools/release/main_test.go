package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestWrongCommandLine(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		args   []string
		reason string
	}{
		"nothing":            {nil, "no command given"},
		"an unknown command": {[]string{"undo"}, `unknown command "undo"`},
		"an unknown flag":    {[]string{commandCI, "--force"}, "flag provided but not defined: -force"},
		"an argument":        {[]string{commandCI, "--commit", testCommit, "now"}, `unexpected argument "now"`},
		"no commit":          {[]string{commandCI}, `--commit is missing or malformed: ""`},
		"a short commit":     {[]string{commandCI, "--commit", testCommit[:12]}, "--commit is missing or malformed"},
		"no ref":             {[]string{commandLongTests, "--commit", testCommit}, `--ref is missing or malformed: ""`},
		"a blank reason":     {[]string{commandLongTests, "--commit", testCommit, "--ref", "main", "--urgent", " "}, `--urgent is missing or malformed: " "`},
		"a reason of two lines": {
			[]string{commandLongTests, "--commit", testCommit, "--ref", "main", "--urgent", "a fix\nfor all"},
			`--urgent is missing or malformed: "a fix\nfor all"`,
		},
		"not the tag of a release": {
			[]string{commandLongTests, "--commit", testCommit, "--ref", "main", "--tag", "main"},
			`--tag is missing or malformed: "main"`,
		},
		"a branch":       {[]string{commandImage, "--commit", testCommit, "--tag", "main"}, `--tag is missing or malformed: "main"`},
		"no v":           {[]string{commandImage, "--commit", testCommit, "--tag", "1.2.3"}, "--tag is missing or malformed"},
		"another suffix": {[]string{commandImage, "--commit", testCommit, "--tag", "v1.2.3-beta.1"}, "--tag is missing or malformed"},
		"an image with a tag": {
			[]string{commandImage, "--commit", testCommit, "--tag", testTag, "--image", testImage + ":1.2.3"},
			"--image is missing or malformed",
		},
		"a tag for a digest": {
			[]string{commandPublish, "--commit", testCommit, "--tag", testTag, "--image", testImage, "--digest", "latest"},
			"--digest is missing or malformed",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.call("", c.args...).require(t, exitUsage, "release: "+c.reason, "usage: release <command>")
			if f.requests != 0 {
				t.Errorf("%d requests were sent", f.requests)
			}
		})
	}
}

func TestRepositoryIsNeeded(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	nothing := func(string) string { return "" }
	status := run(t.Context(), []string{commandCI, "--commit", testCommit}, nothing, web{}, strings.NewReader(""), &log, &log)
	result{status: status, log: log.String()}.require(t, exitUsage, "GITHUB_REPOSITORY is not set")
}

func TestHelp(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	for _, args := range [][]string{{"help"}, {"--help"}, {commandPublish, "--help"}} {
		got := f.call("", args...)
		got.require(t, exitOK)
		for name := range commands {
			requireContains(t, got.stdout, "\n  "+name+" ")
		}
	}
}

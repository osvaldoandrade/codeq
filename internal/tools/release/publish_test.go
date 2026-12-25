package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// builtFiles are the files that the tests attach.
func builtFiles() map[string]string {
	files := map[string]string{"codeq-linux-amd64": "a program", "codeq-server-linux-amd64": "a server"}
	files[sumsFileName] = sumOf(files["codeq-linux-amd64"]) + "  codeq-linux-amd64\n"
	return files
}

const sumsFileName = "SHA256SUMS.txt"

// directory writes files into a new directory.
func directory(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func (f *fakeGitHub) draft(dir, tag string) result {
	f.t.Helper()
	return f.call(testNotes, "draft", "--commit", testCommit, "--tag", tag, "--dir", dir)
}

func (f *fakeGitHub) publish(tag string) result {
	f.t.Helper()
	return f.call("", "publish", "--commit", testCommit, "--tag", tag, "--image", testImage, "--digest", digestOf(indexOf(testCommit)))
}

// requirePublished fails the test when the release of a tag is not public with
// all its files and with its image.
func (f *fakeGitHub) requirePublished(tag string) {
	f.t.Helper()
	found := f.releaseWith(tag)
	if len(found) != 1 || found[0].draft {
		f.t.Fatalf("%s has %d releases, and it is not published", tag, len(found))
	}
	if got := found[0].attached(); !maps.Equal(got, builtFiles()) {
		f.t.Errorf("%s attaches %v", tag, got)
	}
	for _, name := range []string{tag, strings.TrimPrefix(tag, "v")} {
		if got := f.images[name]; got != digestOf(indexOf(testCommit)) {
			f.t.Errorf("the image %s is %q", name, got)
		}
	}
}

// requireLatest fails the test when "latest" is anything but the release of a
// tag and the image of a commit.
func (f *fakeGitHub) requireLatest(tag, commit string) {
	f.t.Helper()
	if f.latest != tag {
		f.t.Errorf("the latest release is %s, want %s", f.latest, tag)
	}
	if got := f.images["latest"]; got != digestOf(indexOf(commit)) {
		f.t.Errorf("the latest image is %s, want the one of %s", f.manifests[got], commit)
	}
}

func TestReleaseIsPublished(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	dir := directory(t, builtFiles())

	f.draft(dir, testTag).require(t, exitOK, "the draft of v1.2.3 has its 3 files")
	draft := f.releaseWith(testTag)[0]
	if !draft.draft || draft.prerelease || draft.text != testNotes {
		t.Errorf("the draft is %+v", draft)
	}
	f.requireLatest("v1.2.2", oldCommit)
	if _, tagged := f.images["1.2.3"]; tagged {
		t.Error("the image is public before the release is")
	}

	f.publish(testTag).require(t, exitOK, "v1.2.3 is published")
	f.requirePublished(testTag)
	f.requireLatest(testTag, testCommit)
}

// A release run breaks off at any request, before GitHub does what it was asked
// for or after it. The next run completes the release, and at no time is a part
// of it public without the parts that come before it.
func TestBrokenRunIsCompletedByTheNextOne(t *testing.T) {
	t.Parallel()
	dir := directory(t, builtFiles())
	attempt := func(f *fakeGitHub) bool {
		return f.draft(dir, testTag).status == exitOK && f.publish(testTag).status == exitOK
	}
	whole := newFakeGitHub(t)
	if !attempt(whole) {
		t.Fatal("the run without a failure fails")
	}
	failed := 0
	for request := 1; request <= whole.requests; request++ {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("request %d, late %t", request, late), func(t *testing.T) {
				f := newFakeGitHub(t)
				f.breakAt, f.breakLate = request, late
				f.afterRequest = func() {
					for _, r := range f.releaseWith(testTag) {
						if !r.draft {
							f.requirePublished(testTag)
						}
					}
					if f.latest == testTag || f.images["latest"] == digestOf(indexOf(testCommit)) {
						f.requirePublished(testTag)
					}
				}
				// A read is tried again at once, a change only by the next run.
				if !attempt(f) {
					failed++
					if !attempt(f) {
						t.Fatal("the second run fails too")
					}
				}
				f.requirePublished(testTag)
				f.requireLatest(testTag, testCommit)
			})
		}
	}
	// The changes: the draft, three files, two tags of the image, the
	// publication and the image's latest.
	if failed != 2*8 {
		t.Errorf("%d runs broke off, want 16", failed)
	}
}

// Running a complete release again changes nothing.
func TestPublishedReleaseIsLeftAlone(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	dir := directory(t, builtFiles())
	f.draft(dir, testTag).require(t, exitOK)
	f.publish(testTag).require(t, exitOK)

	other := directory(t, map[string]string{"codeq-linux-amd64": "built again"})
	f.draft(other, testTag).require(t, exitOK, "v1.2.3 is published, so it stays as it is")
	f.publish(testTag).require(t, exitOK)
	f.requirePublished(testTag)
	f.requireLatest(testTag, testCommit)
}

func TestLatestIsTheHighestFinalVersion(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		tag        string
		published  []string
		prerelease bool
		latest     bool
	}{
		"the next version":                       {tag: "v1.3.0", latest: true},
		"numbers are not text":                   {tag: "v1.2.10", published: []string{"v1.2.9"}, latest: true},
		"a release candidate":                    {tag: "v1.3.0-rc.1", prerelease: true},
		"after its release candidates":           {tag: "v1.3.0", published: []string{"v1.3.0-rc.1", "v1.3.0-rc.2"}, latest: true},
		"a fix for the line before":              {tag: "v1.1.9"},
		"candidates of a later one do not count": {tag: "v1.2.3", published: []string{"v2.0.0-rc.1"}, latest: true},
		"other tags do not count":                {tag: "v1.2.3", published: []string{"sdk-9.9.9", "v9"}, latest: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.tags[c.tag] = testCommit
			for _, tag := range c.published {
				f.publishedBefore(tag)
			}
			f.draft(directory(t, builtFiles()), c.tag).require(t, exitOK)
			f.publish(c.tag).require(t, exitOK)
			f.requirePublished(c.tag)
			if got := f.releaseWith(c.tag)[0].prerelease; got != c.prerelease {
				t.Errorf("prerelease is %t", got)
			}
			if c.latest {
				f.requireLatest(c.tag, testCommit)
			} else {
				f.requireLatest("v1.2.2", oldCommit)
			}
			got := f.call("", "latest", "--tag", c.tag)
			got.require(t, exitOK)
			if want := fmt.Sprintf("latest=%t\n", c.latest); got.stdout != want {
				t.Errorf("latest prints %q, want %q", got.stdout, want)
			}
		})
	}
}

// A draft that is not published yet is not a release that can be the latest.
func TestDraftDoesNotCountForLatest(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	f.publishedBefore("v3.0.0")
	f.releaseWith("v3.0.0")[0].draft = true
	if got := f.call("", "latest", "--tag", testTag); got.stdout != "latest=true\n" {
		t.Errorf("latest prints %q: %s", got.stdout, got.log)
	}
}

func TestDraftIsRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		notes  string
		files  map[string]string
		before func(f *fakeGitHub)
		reason string
	}{
		"the tag names another commit": {before: func(f *fakeGitHub) { f.tags[testTag] = oldCommit }, reason: "names commit " + oldCommit},
		"there is no tag":              {before: func(f *fakeGitHub) { delete(f.tags, testTag) }, reason: "No commit found"},
		"no text":                      {notes: " \n", reason: "the text of the release on the standard input is empty"},
		"no file":                      {files: map[string]string{}, reason: "there is no file in"},
		"an empty file":                {files: map[string]string{"codeq-linux-amd64": ""}, reason: "codeq-linux-amd64 is empty"},
		"a name that GitHub changes":   {files: map[string]string{"codeq linux": "x"}, reason: `"codeq linux" is not a file with a name that GitHub keeps`},
		"two drafts": {
			before: func(f *fakeGitHub) {
				f.publishedBefore(testTag)
				f.publishedBefore(testTag)
			},
			reason: "v1.2.3 has more than one release",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			if c.before != nil {
				c.before(f)
			}
			if c.files == nil {
				c.files = builtFiles()
			}
			if c.notes == "" {
				c.notes = testNotes
			}
			dir := directory(t, c.files)
			got := f.call(c.notes, "draft", "--commit", testCommit, "--tag", testTag, "--dir", dir)
			got.require(t, exitFailed, "release: ", c.reason)
			for _, r := range f.releaseWith(testTag) {
				if r.draft {
					t.Errorf("a draft was created: %+v", r)
				}
			}
		})
	}
}

// What an earlier run left in the draft goes: a file that did not arrive, one
// of another build and one that is not built any more.
func TestDraftGetsExactlyTheFilesOfThisRun(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	f.releases = append(f.releases, &fakeRelease{
		id: f.id(), tag: testTag, text: "edited by hand", draft: true,
		assets: map[string]*fakeAsset{
			"codeq-linux-amd64": {id: f.id(), state: "starter"},
			sumsFileName:        {id: f.id(), state: stateUploaded, content: "other sums"},
			"codeq-plan9-amd64": {id: f.id(), state: stateUploaded, content: "of another time"},
		},
	})
	f.draft(directory(t, builtFiles()), testTag).require(t, exitOK)
	found := f.releaseWith(testTag)
	if len(found) != 1 || !maps.Equal(found[0].attached(), builtFiles()) {
		t.Errorf("the draft attaches %v", found[0].attached())
	}
	if found[0].text != "edited by hand" {
		t.Errorf("the text of the draft became %q", found[0].text)
	}
}

// What GitHub lists at the end has to be what was built.
func TestDraftIsComparedWithTheFiles(t *testing.T) {
	t.Parallel()
	const name, wrong = "codeq-linux-amd64", "does not have codeq-linux-amd64 as it was built"
	cases := map[string]struct {
		change func(assets map[string]*fakeAsset)
		status int
		reason string
	}{
		"all is there":        {func(map[string]*fakeAsset) {}, exitOK, "the draft of v1.2.3 has its 3 files"},
		"without a digest":    {func(a map[string]*fakeAsset) { a[name].noDigest = true }, exitOK, "the draft of v1.2.3 has its 3 files"},
		"a file is missing":   {func(a map[string]*fakeAsset) { delete(a, name) }, exitFailed, wrong},
		"a file is different": {func(a map[string]*fakeAsset) { a[name].content = "b program" }, exitFailed, wrong},
		"cut off, and no digest": {func(a map[string]*fakeAsset) {
			*a[name] = fakeAsset{state: stateUploaded, content: "a", noDigest: true}
		}, exitFailed, wrong},
		"a file did not arrive":   {func(a map[string]*fakeAsset) { a[name].state = "starter" }, exitFailed, wrong},
		"a file of somebody else": {func(a map[string]*fakeAsset) { a["extra"] = &fakeAsset{state: stateUploaded, content: "x"} }, exitFailed, "has extra, which this run did not build"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.afterRequest = func() {
				for _, r := range f.releaseWith(testTag) {
					if len(r.assets) == len(builtFiles()) {
						c.change(r.assets)
						f.afterRequest = nil
					}
				}
			}
			f.draft(directory(t, builtFiles()), testTag).require(t, c.status, c.reason)
		})
	}
}

func TestPublicationIsRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		before func(f *fakeGitHub)
		reason string
	}{
		"there is no draft": {func(f *fakeGitHub) { f.releases = nil }, "there is no release and no draft of v1.2.3"},
		"the tag moved":     {func(f *fakeGitHub) { f.tags[testTag] = oldCommit }, "names commit " + oldCommit},
		"the tag is gone":   {func(f *fakeGitHub) { delete(f.tags, testTag) }, "No commit found"},
		"the image is gone": {func(f *fakeGitHub) { delete(f.manifests, digestOf(indexOf(testCommit))) }, "MANIFEST_UNKNOWN"},
		"the version has another image": {
			func(f *fakeGitHub) { f.images["1.2.3"] = digestOf(indexOf(oldCommit)) },
			testImage + ":1.2.3 is another image already: " + digestOf(indexOf(oldCommit)),
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.draft(directory(t, builtFiles()), testTag).require(t, exitOK)
			c.before(f)
			f.publish(testTag).require(t, exitFailed, "release: ", c.reason)
			for _, r := range f.releaseWith(testTag) {
				if !r.draft {
					t.Error("the release was published")
				}
			}
			f.requireLatest("v1.2.2", oldCommit)
			if _, tagged := f.images["v1.2.3"]; tagged {
				t.Error("the image was tagged")
			}
		})
	}
}

func TestImageOfAnotherCommitIsNotPublished(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	f.draft(directory(t, builtFiles()), testTag).require(t, exitOK)
	got := f.call("", "publish", "--commit", testCommit, "--tag", testTag, "--image", testImage, "--digest", digestOf(indexOf(oldCommit)))
	got.require(t, exitFailed, `is of commit "`+oldCommit+`", not of `+testCommit)
	if _, tagged := f.images["1.2.3"]; tagged {
		t.Error("the image was tagged")
	}
}

func TestImageOfAnEarlierRunIsFound(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		tag    string
		status int
		stdout string
		log    string
	}{
		"not there":                     {tag: "v1.2.3", status: exitOK, log: testImage + ":1.2.3 does not exist yet"},
		"there":                         {tag: "v1.2.4", status: exitOK, stdout: "digest=" + digestOf(indexOf(testCommit)) + "\n", log: "exists"},
		"of another commit":             {tag: "v1.2.2", status: exitFailed, log: `is an image of commit "` + oldCommit + `", not of ` + testCommit},
		"does not say what it was once": {tag: "v0.1.0", status: exitFailed, log: `is an image of commit "", not of ` + testCommit},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeGitHub(t)
			f.images["1.2.4"] = digestOf(indexOf(testCommit))
			f.manifests[digestOf("{}")] = "{}"
			f.images["0.1.0"] = digestOf("{}")
			got := f.call("", "image", "--commit", testCommit, "--tag", c.tag, "--image", testImage)
			got.require(t, c.status, c.log)
			if got.stdout != c.stdout {
				t.Errorf("stdout is %q, want %q", got.stdout, c.stdout)
			}
		})
	}
}

// The registry is not trusted to answer with what a digest stands for.
func TestManifestIsComparedWithItsDigest(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	f.draft(directory(t, builtFiles()), testTag).require(t, exitOK)
	f.manifests[digestOf(indexOf(testCommit))] = indexOf(testCommit) + "\n"
	f.publish(testTag).require(t, exitFailed, "the registry answers for "+digestOf(indexOf(testCommit)))
}

// The releases come in pages.
func TestReleaseOnALaterPageIsFound(t *testing.T) {
	t.Parallel()
	f := newFakeGitHub(t)
	f.publishedBefore("v2.0.0")
	for n := range 120 {
		f.releases = slices.Insert(f.releases, 0, &fakeRelease{id: f.id(), tag: fmt.Sprintf("v0.0.%d", n)})
	}
	if got := f.call("", "latest", "--tag", testTag); got.stdout != "latest=false\n" {
		t.Errorf("latest prints %q: %s", got.stdout, got.log)
	}
}

//go:build unix

package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// The binaries of a release: those of the command, which the installers
// download by these names, and those of the server.
var (
	commandBinaries = []string{
		"codeq-linux-amd64", "codeq-linux-arm64", "codeq-darwin-amd64", "codeq-darwin-arm64",
		"codeq-windows-amd64.exe", "codeq-windows-arm64.exe",
	}
	serverBinaries = []string{
		"codeq-server-linux-amd64", "codeq-server-linux-arm64", "codeq-server-darwin-amd64", "codeq-server-darwin-arm64",
	}
)

// newCheckout returns a sandbox with a git repository in the directory "repo"
// that has the scripts of this one, and its only commit.
func newCheckout(t *testing.T) (*sandbox, string) {
	t.Helper()
	box := newSandbox(t)
	box.machine("awk", "bash", "cat", "dirname", "git", "grep", "mkdir")
	box.standIn("go", "go-release")
	box.write("repo/.go-version", "1.99.0\n")
	box.write("repo/.gitignore", "dist/\n")
	if err := os.Symlink(shipped.Path("scripts"), box.path("repo", "scripts")); err != nil {
		t.Fatal(err)
	}
	box.env["GIT_AUTHOR_DATE"] = "2026-12-24T10:00:00-03:00"
	box.env["GIT_COMMITTER_DATE"] = "2026-12-25T22:30:00-03:00"
	box.git("repo", "init", "--quiet")
	return box, box.commit("repo", "a change")
}

// inCheckout runs a script of scripts/release in the repository.
func (s *sandbox) inCheckout(script string, args ...string) outcome {
	s.t.Helper()
	bash := needProgram(s.t, "bash")
	return s.run(nil, append([]string{bash, "-c", `cd repo && exec "$1" "scripts/release/$2" "${@:3}"`, "-", bash, script}, args...)...)
}

func TestPlanSaysWhatIsReleased(t *testing.T) {
	t.Parallel()
	box, commit := newCheckout(t)
	box.git("repo", "tag", "v1.2.4")
	box.git("repo", "tag", "--annotate", "v1.2.5", "-m", "an annotated tag")
	for tag, version := range map[string]string{
		"v1.2.3":       "1.2.3", // there is no such tag yet
		"v1.2.4":       "1.2.4",
		"v1.2.5":       "1.2.5",
		"v10.20.30":    "10.20.30",
		"v1.3.0-rc.12": "1.3.0-rc.12",
	} {
		got := box.inCheckout("plan.sh", tag)
		got.requireStatus(t, 0)
		if want := fmt.Sprintf("version=%s\ncommit=%s\nbuilt_at=2026-12-26T01:30:00Z\n", version, commit); got.stdout != want {
			t.Errorf("the plan of %s is\n%swant\n%s", tag, got.stdout, want)
		}
	}
}

// CI runs on the commit of a release twice: before it has its tag, and with it.
func TestPreviousIsTheReleaseBefore(t *testing.T) {
	t.Parallel()
	box, _ := newCheckout(t)
	requirePrevious := func(when, want string) {
		t.Helper()
		got := box.inCheckout("previous.sh")
		if want == "" {
			if got.status == 0 || got.stdout != "" || !strings.Contains(got.stderr, "git fetch --tags") {
				t.Errorf("%s: status %d, stdout %q, stderr %q; want an error that says how to get the tags", when, got.status, got.stdout, got.stderr)
			}
			return
		}
		if got.status != 0 || got.stdout != want+"\n" {
			t.Errorf("%s: status %d, stdout %q, stderr %q; want %s", when, got.status, got.stdout, got.stderr, want)
		}
	}
	requirePrevious("before the first release", "")
	for _, commit := range []struct {
		tags []string
		want string
	}{
		{tags: []string{"v0.1.0"}, want: ""},
		{want: "v0.1.0"},
		{tags: []string{"v0.2.0-rc.1"}, want: "v0.1.0"},
		{tags: []string{"nightly"}, want: "v0.1.0"},
		{tags: []string{"v0.2.0-rc.2", "v0.2.0"}, want: "v0.1.0"},
		{want: "v0.2.0"},
	} {
		box.commit("repo", "a change")
		for _, tag := range commit.tags {
			box.git("repo", "tag", tag)
		}
		requirePrevious(fmt.Sprintf("on a commit with the tags %q", commit.tags), commit.want)
	}

	// A fix for an older release is not on the way to this commit.
	box.git("repo", "checkout", "--quiet", "-b", "release/0.1", "v0.1.0")
	box.commit("repo", "a fix")
	requirePrevious("on the branch of the older release", "v0.1.0")
	box.git("repo", "tag", "v0.1.1")
	box.git("repo", "checkout", "--quiet", "main")
	requirePrevious("next to a fix for the older release", "v0.2.0")
}

func TestPlanRefusesOtherTags(t *testing.T) {
	t.Parallel()
	box, _ := newCheckout(t)
	box.git("repo", "tag", "v1.2.4")
	box.commit("repo", "a later change")
	for tag, reason := range map[string]string{
		"1.2.3":             "is not a release tag",
		"v1.2":              "is not a release tag",
		"v1.2.3-beta.1":     "is not a release tag",
		"v1.2.3 v1.2.4":     "is not a release tag",
		"main":              "is not a release tag",
		"v1.2.3\nversion=9": "is not a release tag",
		"v1.2.4":            "v1.2.4 is commit",
	} {
		got := box.inCheckout("plan.sh", tag)
		got.requireStatus(t, 1)
		requireContains(t, got.stderr, "plan.sh: ", reason)
		if got.stdout != "" {
			t.Errorf("a refused tag has the plan %q", got.stdout)
		}
	}
}

func TestBuildMakesEveryBinary(t *testing.T) {
	t.Parallel()
	box, commit := newCheckout(t)
	box.env["GOFLAGS"] = "-tags=mine" // a setting of this machine
	box.inCheckout("build.sh", testTag).requireStatus(t, 0)

	var want []string
	for i, name := range slices.Concat(commandBinaries, serverBinaries) {
		platform := strings.Split(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(name, "codeq-"), "server-"), ".exe"), "-")
		source := "./cmd/codeq"
		if i >= len(commandBinaries) {
			source = "./cmd/server"
		}
		want = append(want, fmt.Sprintf("GOTOOLCHAIN=go1.99.0 GOENV=off GOFLAGS= CGO_ENABLED=0 GOOS=%s GOARCH=%s go build -trimpath -buildvcs=false "+
			"-ldflags -s -w -X main.version=1.2.3 -X main.commit=%s -X main.builtAt=2026-12-26T01:30:00Z -o dist/%s %s", platform[0], platform[1], commit, name, source))
	}
	if got := box.calls(); !slices.Equal(got, want) {
		t.Errorf("go was called with\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	built := box.files("repo/dist")
	slices.Sort(built)
	if names := slices.Sorted(slices.Values(slices.Concat(commandBinaries, serverBinaries))); !slices.Equal(built, names) {
		t.Errorf("dist has %q, want %q", built, names)
	}
}

func TestBuildMakesOneBinary(t *testing.T) {
	t.Parallel()
	box, _ := newCheckout(t)
	box.inCheckout("build.sh", testTag, "codeq-linux-arm64").requireStatus(t, 0)
	if got := box.files("repo/dist"); !slices.Equal(got, []string{"codeq-linux-arm64"}) {
		t.Errorf("dist has %q", got)
	}
}

func TestBuildIsRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		prepare func(box *sandbox)
		args    []string
		reason  string
	}{
		"with a change that is not committed": {
			func(box *sandbox) { box.write("repo/.go-version", "2.0.0\n") },
			[]string{testTag},
			"the checkout has changes",
		},
		"with a file that is not committed": {
			func(box *sandbox) { box.write("repo/cmd/server/extra.go", "package main\n") },
			[]string{testTag},
			"the checkout has changes",
		},
		"for a name that is no tag": {
			func(*sandbox) {}, []string{"main"}, "'main' is not a release tag",
		},
		"of an unknown binary": {
			func(*sandbox) {}, []string{testTag, "codeq-plan9-amd64"}, "there is no binary codeq-plan9-amd64",
		},
		"when the program has no such variable": {
			func(box *sandbox) { box.env["FORGETS"] = "builtAt" },
			[]string{testTag, "codeq-server-darwin-arm64"},
			"codeq-server-darwin-arm64 does not contain 2026-12-26T01:30:00Z",
		},
		"when the program says something else": {
			func(box *sandbox) { box.env["SAYS"] = "codeq version dev (commit unknown, built unknown, go)" },
			[]string{testTag, "codeq-linux-amd64"},
			"codeq-linux-amd64 says that it is another build: codeq version dev",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			box, _ := newCheckout(t)
			c.prepare(box)
			got := box.inCheckout("build.sh", c.args...)
			got.requireStatus(t, 1)
			requireContains(t, got.stderr, c.reason)
		})
	}
}

// Without an answer of git there may be changes. The commit can still be read
// here, so nothing but this check stops the build.
func TestBuildNeedsToKnowOfChanges(t *testing.T) {
	t.Parallel()
	box, _ := newCheckout(t)
	box.write("repo/.git/index", "this is no index")
	box.inCheckout("plan.sh", testTag).requireStatus(t, 0)
	if got := box.inCheckout("build.sh", testTag, "codeq-linux-amd64"); got.status == 0 {
		t.Errorf("it was built: %s", got.stdout)
	}
	if calls := box.calls(); len(calls) != 0 {
		t.Errorf("go was called: %q", calls)
	}
}

func TestTagIsPushedOnce(t *testing.T) {
	t.Parallel()
	box, first := newCheckout(t)
	box.git(".", "init", "--quiet", "--bare", "origin.git")
	box.git("repo", "remote", "add", "origin", box.path("origin.git"))
	tagged := func(tag string) string { return box.git("origin.git", "rev-parse", tag+"^{commit}") }

	box.git("repo", "tag", "--annotate", "v1.0.0", "-m", "an annotated tag")
	box.git("repo", "tag", "v0.9.0")
	box.git("repo", "push", "--quiet", "origin", "v1.0.0", "v0.9.0")
	for _, tag := range []string{testTag, testTag, "v1.0.0", "v0.9.0"} {
		got := box.inCheckout("push-tag.sh", tag)
		got.requireStatus(t, 0)
		if got := tagged(tag); got != first {
			t.Errorf("%s is on %s, want %s", tag, got, first)
		}
	}

	second := box.commit("repo", "a later change")
	for _, tag := range []string{testTag, "v1.0.0", "v0.9.0"} {
		got := box.inCheckout("push-tag.sh", tag)
		got.requireStatus(t, 1)
		requireContains(t, got.stderr, tag+" is on commit "+first+" already, not on "+second)
		if got := tagged(tag); got != first {
			t.Errorf("%s moved to %s", tag, got)
		}
	}
	box.git("repo", "remote", "set-url", "origin", box.path("nowhere"))
	if got := box.inCheckout("push-tag.sh", "v1.2.4"); got.status == 0 {
		t.Errorf("a tag was pushed to nowhere: %s", got.stdout)
	}
}

// The message of a tag says whether its release waits for the long tests, and the
// gate of the release reads it there.
func TestTagSaysWhyItIsUrgent(t *testing.T) {
	t.Parallel()
	const reason = `it closes a hole; "quotes", $HOME and 'more' stay`
	box, commit := newCheckout(t)
	box.git(".", "init", "--quiet", "--bare", "origin.git")
	box.git("repo", "remote", "add", "origin", box.path("origin.git"))
	message := func(tag string) string {
		return box.git("origin.git", "for-each-ref", "--format=%(contents)", "refs/tags/"+tag)
	}

	// Every tag is annotated. One that is left in the clone does not matter.
	box.git("repo", "tag", testTag)
	box.inCheckout("push-tag.sh", testTag, "").requireStatus(t, 0)
	tagger := box.git("origin.git", "for-each-ref", "--format=%(objecttype) %(*objectname) %(taggername) %(taggeremail)", "refs/tags/"+testTag)
	if want := "tag " + commit + " github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com>"; tagger != want {
		t.Errorf("the tag is %q, want %q", tagger, want)
	}
	if got := message(testTag); got != testTag || urgentReason(got) != "" {
		t.Errorf("the message of a release that waits is %q", got)
	}

	for range 2 { // the second time, the tag is there with its reason
		box.inCheckout("push-tag.sh", "v1.2.4", reason).requireStatus(t, 0)
		if got := urgentReason(message("v1.2.4")); got != reason {
			t.Errorf("the reason in %q is %q, want %q", message("v1.2.4"), got, reason)
		}
	}

	// The message of a tag that is there stays, so a reason would get lost.
	box.git("repo", "commit", "--quiet", "--allow-empty", "-m", "a change\n\nUrgent: not of the tag")
	box.git("repo", "push", "--quiet", "origin", "HEAD:refs/tags/v1.2.5")
	box.inCheckout("push-tag.sh", "v1.2.6").requireStatus(t, 0)
	for _, tag := range []string{"v1.2.5", "v1.2.6"} {
		got := box.inCheckout("push-tag.sh", tag, reason)
		got.requireStatus(t, 1)
		requireContains(t, got.stderr, "it does not say why it is urgent", "git push --delete origin "+tag)
	}
}

// newBuiltRelease returns a sandbox with the files of a release in the
// directory "dist" and with their checksums.
func newBuiltRelease(t *testing.T) *sandbox {
	t.Helper()
	box := newSandbox(t)
	box.machine("awk", "bash", "cmp", "dirname", "jq", "mkdir", "shasum", "tar")
	for _, name := range []string{"cosign", "gh"} {
		box.standIn(name, "program")
	}
	box.standIn("docker", "docker")
	files := map[string]string{"codeq.v1.yaml": "openapi", testChart: "the chart"}
	for _, name := range slices.Concat(commandBinaries, serverBinaries) {
		files[name] = "the binary " + name
		files[name+".spdx.json"] = "what is in " + name
	}
	for name, content := range files {
		box.write("dist/"+name, content)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		box.setImage(arch, files["codeq-server-linux-"+arch])
	}
	box.setPlatforms("amd64", "arm64")
	box.write("dist/"+sumsFile, sumsOf(files))
	box.write("dist/"+sumsFile+".sigstore.json", "a signature")
	maps.Copy(box.env, map[string]string{
		"GITHUB_REPOSITORY":   testRepo,
		"GITHUB_WORKFLOW_REF": testRepo + "/.github/workflows/release.yml@refs/tags/" + testTag,
	})
	return box
}

// setImage makes a server the one in the image for an architecture.
func (s *sandbox) setImage(arch, server string) {
	s.t.Helper()
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	if err := w.WriteHeader(&tar.Header{Name: "codeq-server", Mode: 0o755, Size: int64(len(server))}); err != nil {
		s.t.Fatal(err)
	}
	if _, err := w.Write([]byte(server)); err != nil {
		s.t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		s.t.Fatal(err)
	}
	s.write("image/"+arch, archive.String())
}

const builtImage = testImage + "@sha256:0123"

// platformImage names the image for one architecture that is part of builtImage.
func platformImage(arch string) string {
	return testImage + "@sha256:" + sumOf("the image for "+arch)
}

// setPlatforms makes the image one for these architectures on Linux, and for one
// of them on another system.
func (s *sandbox) setPlatforms(archs ...string) {
	s.t.Helper()
	list := []string{`{"digest":"sha256:` + sumOf("another system") + `","platform":{"os":"windows","architecture":"amd64"}}`}
	for _, arch := range archs {
		_, digest, _ := strings.Cut(platformImage(arch), "@")
		list = append(list, `{"digest":"`+digest+`","platform":{"os":"linux","architecture":"`+arch+`"}}`)
	}
	s.write("image/index.json", `{"manifests":[`+strings.Join(list, ",")+`]}`)
}

func (s *sandbox) verify() outcome {
	s.t.Helper()
	return s.script(needProgram(s.t, "bash"), "scripts/release/verify.sh", s.path("dist"), builtImage)
}

func TestVerifyChecksEverythingThatIsReleased(t *testing.T) {
	t.Parallel()
	box := newBuiltRelease(t)
	box.verify().requireStatus(t, 0)
	calls := box.calls()
	const (
		signer   = "--certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-identity https://github.com/osvaldoandrade/codeq/.github/workflows/release.yml@refs/tags/v1.2.3"
		from     = " --repo osvaldoandrade/codeq --signer-workflow osvaldoandrade/codeq/.github/workflows/release.yml --source-ref refs/tags/v1.2.3"
		withSBOM = " --predicate-type https://spdx.dev/Document/v2.3"
	)
	want := []string{
		"docker buildx imagetools inspect --raw " + builtImage,
		"docker create --platform linux/amd64 " + platformImage("amd64"), "docker cp amd64:/app/codeq-server -", "docker rm amd64",
		"docker create --platform linux/arm64 " + platformImage("arm64"), "docker cp arm64:/app/codeq-server -", "docker rm arm64",
		"cosign verify-blob " + signer + " --bundle SHA256SUMS.txt.sigstore.json SHA256SUMS.txt",
		"cosign verify " + signer + " " + builtImage,
		"gh attestation verify codeq.v1.yaml" + from,
		"gh attestation verify " + testChart + from,
		"gh attestation verify oci://" + builtImage + from,
		"gh attestation verify oci://" + builtImage + withSBOM + from,
	}
	for _, name := range slices.Concat(commandBinaries, serverBinaries) {
		want = append(want, "gh attestation verify "+name+from, "gh attestation verify "+name+withSBOM+from, "gh attestation verify "+name+".spdx.json"+from)
	}
	slices.Sort(calls)
	slices.Sort(want)
	if !slices.Equal(calls, want) {
		t.Errorf("the calls are\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestVerifyRefuses(t *testing.T) {
	t.Parallel()
	const server = "codeq-server-linux-arm64"
	cases := map[string]struct {
		prepare func(box *sandbox)
		reason  string
	}{
		"another file": {
			func(box *sandbox) { box.write("dist/"+server, "another program") }, server + ": FAILED",
		},
		"a missing file": {
			func(box *sandbox) { box.remove("dist/" + server) }, server + ": FAILED open or read",
		},
		"a file that is not listed": {
			func(box *sandbox) { box.write("dist/codeq-server-linux", "x") }, "does not list codeq-server-linux\n",
		},
		"a list that is cut off": {
			func(box *sandbox) { box.write("dist/"+sumsFile, sumOf("x")+"  codeq-lin") }, "codeq-lin: FAILED open or read",
		},
		"an image with another server": {
			func(box *sandbox) { box.setImage("arm64", "another program") }, "for linux/arm64 is not codeq-server-linux-arm64",
		},
		"an image for one platform only": {
			func(box *sandbox) { box.setPlatforms("amd64") }, builtImage + " lists no single image for linux/arm64",
		},
		"an image with a platform twice": {
			func(box *sandbox) { box.setPlatforms("amd64", "arm64", "arm64") }, builtImage + " lists no single image for linux/arm64",
		},
		"an image that lists no platforms": {
			func(box *sandbox) { box.write("image/index.json", `{"layers":[]}`) }, builtImage + " lists no single image for linux/amd64",
		},
		"an image that is not there": {
			func(box *sandbox) { box.remove("image/index.json") }, "image/index.json",
		},
		"no signature of the list": {
			func(box *sandbox) { box.env["FAILS"] = "verify-blob" }, "cosign: refused",
		},
		"no signature of the image": {
			func(box *sandbox) { box.env["FAILS"] = "release.yml@refs/tags/v1.2.3 " + testImage }, "cosign: refused",
		},
		"no provenance": {
			func(box *sandbox) { box.env["FAILS"] = "verify " + server + " --repo" }, "gh: refused",
		},
		"no bill of materials": {
			func(box *sandbox) { box.env["FAILS"] = "verify " + server + " --predicate-type" }, "gh: refused",
		},
		"no provenance of the image": {
			func(box *sandbox) { box.env["FAILS"] = "verify oci://" + builtImage + " --repo" }, "gh: refused",
		},
		"no bill of materials of the image": {
			func(box *sandbox) { box.env["FAILS"] = "verify oci://" + builtImage + " --predicate-type" }, "gh: refused",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			box := newBuiltRelease(t)
			c.prepare(box)
			got := box.verify()
			if got.status == 0 {
				t.Error("the release passes")
			}
			requireContains(t, got.stdout+got.stderr, c.reason)
		})
	}
}

const foundCodeQ = `{"packages":[{"name":"gopkg.in/yaml.v3"},{"name":"github.com/osvaldoandrade/codeq"}]}`

func TestEveryBinaryAndTheImageAreDescribed(t *testing.T) {
	t.Parallel()
	box := newBuiltRelease(t)
	box.standIn("syft", "syft")
	box.write("found", foundCodeQ)
	bash := needProgram(t, "bash")
	box.script(bash, "scripts/release/sbom.sh", testTag, "dist", builtImage, "sboms").requireStatus(t, 0)

	var want, files []string
	for _, name := range slices.Concat(commandBinaries, serverBinaries) {
		want = append(want, "syft scan file:dist/"+name+" --quiet --source-name "+name+" --source-version 1.2.3 --output spdx-json=sboms/"+name+".spdx.json")
		files = append(files, name+".spdx.json")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		name := "codeq-service-linux-" + arch
		want = append(want, "syft scan registry:"+builtImage+" --platform linux/"+arch+" --quiet --source-name "+name+" --source-version 1.2.3 --output spdx-json=sboms/"+name+".spdx.json")
		files = append(files, name+".spdx.json")
	}
	if got := box.calls(); !slices.Equal(got, want) {
		t.Errorf("syft was called with\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	slices.Sort(files)
	if got := slices.Sorted(slices.Values(box.files("sboms"))); !slices.Equal(got, files) {
		t.Errorf("the bills of materials are %q, want %q", got, files)
	}

	box.write("found", `{"packages":[{"name":"something"}]}`)
	got := box.script(bash, "scripts/release/sbom.sh", testTag, "dist", builtImage, "sboms")
	got.requireStatus(t, 1)
	requireContains(t, got.stderr, "syft did not find codeQ in file:dist/codeq-linux-amd64")

	box.write("found", foundCodeQ)
	box.env["FAILS"] = "--platform linux/arm64"
	if got := box.script(bash, "scripts/release/sbom.sh", testTag, "dist", builtImage, "sboms"); got.status == 0 {
		t.Error("the failure of syft is not noticed")
	}
}

func newPackage(t *testing.T) *sandbox {
	t.Helper()
	box := newSandbox(t)
	box.machine("bash", "dirname", "jq", "mktemp", "rm")
	box.standIn("npm", "npm")
	box.standIn("sleep", "program")
	box.write("registry", `["0.3.2", "0.3.3"]`+"\n")
	box.write("installed", "\n")
	return box
}

func (s *sandbox) publishNpm(tag string) outcome {
	s.t.Helper()
	return s.script(needProgram(s.t, "bash"), "scripts/release/publish-npm.sh", tag)
}

// npm moves the dist-tag of a version that is published. "latest", which a
// plain npm install takes, is for the highest final version only.
func TestPackageIsPublishedUnderItsDistTag(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ tag, registry, distTag string }{
		{"v1.2.3", `["0.3.2", "0.3.3"]`, "latest"},
		{"v1.2.3", `["1.2.2"]`, "latest"},
		{"v1.2.10", `["1.2.9", "1.2.1"]`, "latest"},
		{"v1.2.3", `["1.2.3-rc.1", "1.3.0-rc.1", "2.0.0-beta"]`, "latest"},
		{"v1.2.3", `["1.10.0", "1.2.2"]`, "release-1.2"},
		{"v1.3.0-rc.1", `["1.2.2"]`, "next"},
		{"v1.1.0-rc.1", `["1.2.2"]`, "next"},
	} {
		t.Run(c.tag+" after "+c.registry, func(t *testing.T) {
			t.Parallel()
			box := newPackage(t)
			box.write("registry", c.registry+"\n")
			got := box.publishNpm(c.tag)
			got.requireStatus(t, 0)
			version := strings.TrimPrefix(c.tag, "v")
			requireContains(t, got.stdout, "codeq version "+version+" ")
			var published, installed []string
			for _, call := range box.calls() {
				switch {
				case strings.HasPrefix(call, "npm publish "):
					published = append(published, call)
				case strings.HasPrefix(call, "npm install "):
					installed = append(installed, call)
				}
			}
			if want := []string{"npm publish --access public --provenance --tag " + c.distTag}; !slices.Equal(published, want) {
				t.Errorf("the publication is %q, want %q", published, want)
			}
			if len(installed) != 1 || !strings.HasSuffix(installed[0], " --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq@"+version) {
				t.Errorf("the installation is %q", installed)
			}
			if left := box.files("tmp"); len(left) != 0 {
				t.Errorf("%q is left behind", left)
			}
		})
	}
}

func TestPackageIsNotPublishedTwice(t *testing.T) {
	t.Parallel()
	box := newPackage(t)
	box.write("registry", `["0.3.3", "1.2.3"]`+"\n")
	got := box.publishNpm(testTag)
	got.requireStatus(t, 0)
	requireContains(t, got.stdout, "@osvaldoandrade/codeq@1.2.3 is on the registry already", "codeq version 1.2.3 ")
	for _, call := range box.calls() {
		if strings.HasPrefix(call, "npm publish") {
			t.Errorf("it was published again: %s", call)
		}
	}
}

func TestPackageThatDoesNotWorkFails(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(box *sandbox){
		"the registry does not answer": func(box *sandbox) { box.env["FAILS"] = "view" },
		"it cannot get its version":    func(box *sandbox) { box.env["FAILS"] = "version" },
		"npm refuses it":               func(box *sandbox) { box.env["FAILS"] = "publish" },
		"it cannot be installed":       func(box *sandbox) { box.env["FAILS"] = "install" },
		"it installs another version":  func(box *sandbox) { box.write("installed", "1.2.30\n") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			box := newPackage(t)
			prepare(box)
			if got := box.publishNpm(testTag); got.status == 0 {
				t.Errorf("the script has success:\n%s\n%s", got.stdout, got.stderr)
			}
			if left := box.files("tmp"); len(left) != 0 {
				t.Errorf("%q is left behind", left)
			}
		})
	}
}

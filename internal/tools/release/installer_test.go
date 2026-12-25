//go:build unix

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// The release that the tests of install.sh install.
const (
	testTag     = "v1.2.3"
	testBinary  = "the program of " + testTag
	oldBinary   = "the program that was installed before"
	linuxBinary = "codeq-linux-amd64"
	releaseWeb  = "web/github.com/osvaldoandrade/codeq/releases/download/" + testTag + "/"
	latestWeb   = "web/api.github.com/repos/osvaldoandrade/codeq/releases/latest"
	sumsFile    = "SHA256SUMS.txt"
)

func sumOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// sumsOf returns the SHA256SUMS.txt of files, given as name and content.
func sumsOf(files map[string]string) string {
	var sums strings.Builder
	for _, name := range slices.Sorted(maps.Keys(files)) {
		sums.WriteString(sumOf(files[name]) + "  " + name + "\n")
	}
	return sums.String()
}

// newInstall returns a sandbox for install.sh on linux/amd64, with a release
// that has the binary of that platform and an older codeq in the install
// directory.
func newInstall(t *testing.T) *sandbox {
	t.Helper()
	box := newSandbox(t)
	box.machine("basename", "cat", "chmod", "cp", "dirname", "grep", "head", "mkdir", "mktemp", "mv", "rm", "sed")
	box.checksumTool(checksumTools(t)[0])
	box.standIn("curl", "curl")
	box.standIn("uname", "uname")
	// A build from source would call these.
	box.standIn("git", "fails")
	box.standIn("go", "fails")

	box.write(releaseWeb+linuxBinary, testBinary)
	box.write(releaseWeb+sumsFile, sumsOf(map[string]string{linuxBinary: testBinary, "codeq-darwin-arm64": "other"}))
	box.write(latestWeb, `{"url":"x","tag_name":"`+testTag+`","body":"say \"tag_name\": \"v9.9.9\""}`)
	box.write("target/codeq", oldBinary)

	maps.Copy(box.env, map[string]string{
		"SYSTEM":            "Linux",
		"MACHINE":           "x86_64",
		"CODEQ_INSTALL_REF": testTag,
		"CODEQ_INSTALL_DIR": box.path("target"),
	})
	return box
}

// checksumTools returns the programs of this machine that install.sh can check
// a file with.
func checksumTools(t *testing.T) []string {
	t.Helper()
	var tools []string
	for _, name := range []string{"sha256sum", "shasum"} {
		if _, err := exec.LookPath(name); err == nil {
			tools = append(tools, name)
		}
	}
	if len(tools) == 0 {
		t.Fatal("neither sha256sum nor shasum is installed")
	}
	return tools
}

// checksumTool gives the sandbox exactly this checksum program.
func (s *sandbox) checksumTool(name string) {
	s.t.Helper()
	s.remove("bin/sha256sum")
	s.remove("bin/shasum")
	s.machine(name)
}

// requireInstalled fails the test when the install directory holds anything
// but codeq with this content, or when a temporary file is left.
func (s *sandbox) requireInstalled(content string) {
	s.t.Helper()
	if got := s.files("target"); !slices.Equal(got, []string{"codeq"}) {
		s.t.Fatalf("the install directory holds %q, want codeq alone", got)
	}
	if got := s.read("target/codeq"); got != content {
		s.t.Errorf("codeq is %q, want %q", got, content)
	}
	info, err := os.Stat(s.path("target", "codeq"))
	if err != nil {
		s.t.Fatal(err)
	}
	if content != oldBinary && info.Mode().Perm() != 0o755 {
		s.t.Errorf("codeq has mode %v", info.Mode())
	}
	if got := s.files("tmp"); len(got) != 0 {
		s.t.Errorf("the script left %q in the temporary directory", got)
	}
}

// requireRefused fails the test when install.sh did anything but say why it
// refused the download.
func (s *sandbox) requireRefused(got outcome, reason ...string) {
	s.t.Helper()
	got.requireStatus(s.t, 1)
	requireContains(s.t, got.stderr, reason...)
	requireContains(s.t, got.stderr, "[codeq] error: ", "Nothing was installed.")
	if strings.Contains(got.stdout, "done") {
		s.t.Errorf("a refused installation says that it is done:\n%s", got.stdout)
	}
	s.requireInstalled(oldBinary)
	for _, call := range s.calls() {
		if strings.HasPrefix(call, "git ") || strings.HasPrefix(call, "go ") {
			s.t.Errorf("a refused download was followed by a build from source: %s", call)
		}
	}
}

func TestInstallerInstallsWhatItChecked(t *testing.T) {
	t.Parallel()
	sum := sumOf(testBinary)
	cases := map[string]func(box *sandbox){
		"of a tag":           func(*sandbox) {},
		"of the latest":      func(box *sandbox) { delete(box.env, "CODEQ_INSTALL_REF") },
		"in binary mode":     func(box *sandbox) { box.env["CODEQ_INSTALL_MODE"] = "binary" },
		"listed in dist":     func(box *sandbox) { box.write(releaseWeb+sumsFile, sum+"  dist/"+linuxBinary+"\n") },
		"listed as a binary": func(box *sandbox) { box.write(releaseWeb+sumsFile, sum+" *"+linuxBinary+"\n") },
		"with wget":          func(box *sandbox) { box.remove("bin/curl"); box.standIn("wget", "wget") },
		"without mktemp":     func(box *sandbox) { box.remove("bin/mktemp") },
	}
	for name, prepare := range cases {
		for shellName, shell := range shells(t) {
			t.Run(name+"/"+shellName, func(t *testing.T) {
				t.Parallel()
				box := newInstall(t)
				prepare(box)
				got := box.script(shell, "install.sh")
				got.requireStatus(t, 0)
				requireContains(t, got.stdout, "checksum matches: "+sum, "done: codeq "+testTag+" installed")
				box.requireInstalled(testBinary)
			})
		}
	}
}

func TestInstallerRefusesWhatItCannotCheck(t *testing.T) {
	t.Parallel()
	const (
		binary = releaseWeb + linuxBinary
		sums   = releaseWeb + sumsFile
	)
	line := sumOf(testBinary) + "  " + linuxBinary + "\n"
	malformed := sumsFile + " of " + testTag + " is malformed"
	cases := map[string]struct {
		prepare func(box *sandbox)
		reason  []string
	}{
		"another binary": {
			func(box *sandbox) { box.write(binary, testBinary+"!") },
			[]string{"the checksum of " + linuxBinary, "expected: " + sumOf(testBinary), "got:      " + sumOf(testBinary+"!")},
		},
		"an empty binary": {
			func(box *sandbox) { box.write(binary, "") },
			[]string{"expected: " + sumOf(testBinary), "got:      " + sumOf("")},
		},
		"half a binary": {
			func(box *sandbox) { box.write(binary, testBinary[:9]); box.write(binary+".cut", "") },
			[]string{linuxBinary + " of " + testTag + " could not be downloaded completely"},
		},
		"no binary": {
			func(box *sandbox) { box.remove(binary) },
			[]string{linuxBinary + " of " + testTag + " could not be downloaded completely"},
		},
		"no checksums": {
			func(box *sandbox) { box.remove(sums) },
			[]string{sumsFile + " of " + testTag + " could not be downloaded", "/releases"},
		},
		"half the checksums": {
			func(box *sandbox) { box.write(sums+".cut", "") },
			[]string{sumsFile + " of " + testTag + " could not be downloaded"},
		},
		"empty checksums": {
			func(box *sandbox) { box.write(sums, "") },
			[]string{"does not list " + linuxBinary},
		},
		"a page instead of checksums": {
			func(box *sandbox) { box.write(sums, "<html>\n"+line+"</html>\n") },
			[]string{malformed, "line 1 is not a checksum and a file name"},
		},
		"an empty line after the good one": {
			func(box *sandbox) { box.write(sums, line+"\n") },
			[]string{malformed, "line 2 is not"},
		},
		"checksums without the last line end": {
			func(box *sandbox) { box.write(sums, line+line[:70]) },
			[]string{malformed, "ends in the middle of a line"},
		},
		"a short checksum": {
			func(box *sandbox) { box.write(sums, line[1:]) },
			[]string{malformed, "line 1 is not"},
		},
		"a checksum in capitals": {
			func(box *sandbox) { box.write(sums, strings.ToUpper(line[:64])+line[64:]) },
			[]string{malformed, "line 1 is not"},
		},
		"a file of another directory": {
			func(box *sandbox) { box.write(sums, line[:66]+"other/"+line[66:]) },
			[]string{malformed, "line 1 is not"},
		},
		"checksums of other files": {
			func(box *sandbox) { box.write(sums, line[:66]+"x"+line[66:]+line[:66]+linuxBinary+".exe\n") },
			[]string{"does not list " + linuxBinary},
		},
		"two checksums": {
			func(box *sandbox) { box.write(sums, line+sumOf("other")+"  dist/"+linuxBinary+"\n") },
			[]string{malformed, "it lists " + linuxBinary + " twice"},
		},
		"no program to download with": {
			func(box *sandbox) { box.remove("bin/curl") },
			[]string{"neither curl nor wget is available", sumsFile + " of " + testTag + " could not be downloaded"},
		},
		"no checksum tool": {
			func(box *sandbox) { box.remove("bin/sha256sum"); box.remove("bin/shasum") },
			[]string{"neither sha256sum nor shasum is available", "CODEQ_INSTALL_MODE=source"},
		},
		"a checksum tool that fails": {
			func(box *sandbox) { box.remove("bin/shasum"); box.standIn("sha256sum", "fails") },
			[]string{"the checksum of " + linuxBinary + " could not be computed"},
		},
		"a checksum tool that says nothing": {
			func(box *sandbox) { box.remove("bin/shasum"); box.link("sha256sum", needProgram(box.t, "true")) },
			[]string{"expected: " + sumOf(testBinary)},
		},
	}
	for name, tc := range cases {
		for shellName, shell := range shells(t) {
			t.Run(name+"/"+shellName, func(t *testing.T) {
				t.Parallel()
				box := newInstall(t)
				tc.prepare(box)
				box.requireRefused(box.script(shell, "install.sh"), tc.reason...)
			})
		}
	}
}

func TestInstallerDownloadsNoBinaryThatItCouldNotCheck(t *testing.T) {
	t.Parallel()
	box := newInstall(t)
	box.write(releaseWeb+sumsFile, "")
	box.requireRefused(box.script(posix, "install.sh"))
	for _, call := range box.calls() {
		if strings.HasSuffix(call, linuxBinary) {
			t.Errorf("the binary was downloaded: %s", call)
		}
	}
}

func TestInstallerUsesEitherChecksumTool(t *testing.T) {
	t.Parallel()
	for _, tool := range checksumTools(t) {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			box := newInstall(t)
			box.checksumTool(tool)
			box.script(posix, "install.sh").requireStatus(t, 0)
			box.requireInstalled(testBinary)

			box = newInstall(t)
			box.checksumTool(tool)
			box.write(releaseWeb+linuxBinary, "another program")
			box.requireRefused(box.script(posix, "install.sh"), "got:      "+sumOf("another program"))
		})
	}
}

func TestInstallerLeavesTheInstallDirectoryAlone(t *testing.T) {
	t.Parallel()
	t.Run("when it cannot write to it", func(t *testing.T) {
		t.Parallel()
		if os.Getuid() == 0 {
			t.Skip("root can write everywhere")
		}
		box := newInstall(t)
		if err := os.Chmod(box.path("target"), 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(box.path("target"), 0o755) })
		got := box.script(posix, "install.sh")
		got.requireStatus(t, 1)
		requireContains(t, got.stderr, "cannot write to "+box.path("target"), "CODEQ_INSTALL_DIR")
		box.requireInstalled(oldBinary)
	})
	t.Run("when the disk is full", func(t *testing.T) {
		t.Parallel()
		box := newInstall(t)
		box.standIn("cp", "cp")
		box.env["DURING_COPY"] = "disk full"
		got := box.script(posix, "install.sh")
		got.requireStatus(t, 1)
		requireContains(t, got.stderr, "cannot write "+box.path("target", "codeq"))
		box.requireInstalled(oldBinary)
	})
	t.Run("when codeq is a directory", func(t *testing.T) {
		t.Parallel()
		box := newInstall(t)
		box.env["CODEQ_INSTALL_DIR"] = box.path("dir")
		box.write("dir/codeq/file", "")
		got := box.script(posix, "install.sh")
		got.requireStatus(t, 1)
		requireContains(t, got.stderr, "is a directory")
		if files := box.files("dir"); !slices.Equal(files, []string{"codeq", "codeq/file"}) {
			t.Errorf("the install directory holds %q", files)
		}
	})
}

func TestInstallerCleansUpWhenItIsInterrupted(t *testing.T) {
	t.Parallel()
	for name, sig := range map[string]syscall.Signal{"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "TERM": syscall.SIGTERM} {
		for shellName, shell := range shells(t) {
			t.Run(name+"/"+shellName, func(t *testing.T) {
				t.Parallel()
				if signal.Ignored(sig) {
					t.Skip("the tests were started with this signal ignored, and so is the script")
				}
				box := newInstall(t)
				box.standIn("cp", "cp")
				box.env["DURING_COPY"] = name
				box.script(shell, "install.sh").requireStatus(t, 128+int(sig))
				box.requireInstalled(oldBinary)
			})
		}
	}
}

// Whoever pipes a download into a shell runs what has arrived when the
// connection breaks.
func TestInstallerDoesNothingWhenItArrivesCutOff(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(shipped.Path("install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const call = "main \"$@\"\n"
	body, found := strings.CutSuffix(string(data), call)
	if !found {
		t.Fatalf("install.sh does not end with %q", call)
	}
	// Up to the call, and at the end of every tenth line before it. With the
	// name in the call complete, all of the script has arrived.
	cuts := []int{len(body), len(body) + len("mai"), len(body) + len("main \"")}
	end := 0
	for i, line := range strings.SplitAfter(body, "\n") {
		if end += len(line); i%10 == 0 {
			cuts = append(cuts, end)
		}
	}
	box := newInstall(t)
	for _, cut := range cuts {
		box.run(strings.NewReader(string(data[:cut])), posix...)
		if calls := box.calls(); len(calls) != 0 {
			t.Fatalf("the first %d bytes of the script run %q", cut, calls)
		}
	}
	box.requireInstalled(oldBinary)

	box.run(strings.NewReader(string(data)), posix...).requireStatus(t, 0)
	box.requireInstalled(testBinary)
}

func TestInstallerSendsTheTokenToTheAPIOnly(t *testing.T) {
	t.Parallel()
	for _, program := range []string{"curl", "wget"} {
		t.Run(program, func(t *testing.T) {
			t.Parallel()
			box := newInstall(t)
			box.remove("bin/curl")
			box.standIn(program, program)
			box.env["GITHUB_TOKEN"] = "a-secret"
			delete(box.env, "CODEQ_INSTALL_REF")
			box.script(posix, "install.sh").requireStatus(t, 0)
			calls := box.calls()
			if len(calls) != 3 {
				t.Fatalf("%d requests, want the release, its checksums and the binary: %q", len(calls), calls)
			}
			for _, call := range calls {
				toAPI := strings.Contains(call, " https://api.github.com/")
				if sent := strings.Contains(call, "a-secret"); sent != toAPI {
					t.Errorf("token sent: %v in %s", sent, call)
				}
			}
		})
	}
}

func TestInstallerBuildsFromSourceOnlyWithoutARelease(t *testing.T) {
	t.Parallel()
	isGit := func(call string) bool { return strings.HasPrefix(call, "git ") }
	cases := map[string]struct {
		prepare func(box *sandbox)
		reason  string
	}{
		"for another platform": {
			func(box *sandbox) { box.env["SYSTEM"], box.env["MACHINE"] = "FreeBSD", "riscv64" },
			"there is no binary for this platform (FreeBSD riscv64)",
		},
		"at a branch": {
			func(box *sandbox) { box.env["CODEQ_INSTALL_REF"] = "main" },
			"'main' is not the tag of a release",
		},
		"when the latest release is not known": {
			func(box *sandbox) { delete(box.env, "CODEQ_INSTALL_REF"); box.remove(latestWeb) },
			"the latest release of osvaldoandrade/codeq could not be determined",
		},
		"when nothing can download it": {
			func(box *sandbox) { delete(box.env, "CODEQ_INSTALL_REF"); box.remove("bin/curl") },
			"the latest release of osvaldoandrade/codeq could not be determined",
		},
		"when the answer names no release": {
			func(box *sandbox) {
				delete(box.env, "CODEQ_INSTALL_REF")
				box.write(latestWeb, `{"tag_name":"v1/../../other"}`)
			},
			"the latest release of osvaldoandrade/codeq could not be determined",
		},
	}
	for name, tc := range cases {
		for shellName, shell := range shells(t) {
			t.Run(name+"/"+shellName, func(t *testing.T) {
				t.Parallel()
				box := newInstall(t)
				tc.prepare(box)
				got := box.script(shell, "install.sh")
				got.requireStatus(t, 1) // the git of the sandbox fails
				requireContains(t, got.stdout, tc.reason, "falling back to source build")
				if calls := box.calls(); !slices.ContainsFunc(calls, isGit) {
					t.Errorf("no build from source was started: %q", calls)
				}
				box.requireInstalled(oldBinary)

				box = newInstall(t)
				tc.prepare(box)
				box.env["CODEQ_INSTALL_MODE"] = "binary"
				got = box.script(shell, "install.sh")
				got.requireStatus(t, 1)
				requireContains(t, got.stderr, "error: "+tc.reason)
				if calls := box.calls(); slices.ContainsFunc(calls, isGit) {
					t.Errorf("binary mode started a build from source: %q", calls)
				}
			})
		}
	}
}

// The git of the sandbox is the real one, with the address of the repository
// pointing to a local one. The go of the sandbox copies the source instead of
// building it, so what is installed tells which revision it was.
func TestInstallerBuildsFromSourceAtAnyRef(t *testing.T) {
	t.Parallel()
	origin := newSandbox(t)
	git := func(args ...string) string {
		t.Helper()
		got := origin.run(nil, append([]string{
			needProgram(t, "git"), "-C", origin.path("home"),
			"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main",
		}, args...)...)
		got.requireStatus(t, 0)
		return strings.TrimSpace(got.stdout)
	}
	commit := func(content string) string {
		t.Helper()
		origin.write("home/cmd/codeq/main.go", content)
		git("add", ".")
		git("commit", "--quiet", "-m", content)
		return git("rev-parse", "HEAD")
	}
	git("init", "--quiet")
	commit("the first commit")
	git("tag", testTag)
	second := commit("the second commit")
	git("checkout", "--quiet", "-b", "release/1.2")
	commit("the release branch")
	git("checkout", "--quiet", "main")
	commit("the head of main")

	for ref, want := range map[string]string{
		"latest":      "the head of main",
		"main":        "the head of main",
		"release/1.2": "the release branch",
		testTag:       "the first commit",
		second:        "the second commit",
	} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			box := newInstall(t)
			box.machine("git")
			box.standIn("go", "go")
			maps.Copy(box.env, map[string]string{
				"CODEQ_INSTALL_MODE": "source",
				"CODEQ_INSTALL_REF":  ref,
				"GIT_CONFIG_COUNT":   "1",
				"GIT_CONFIG_KEY_0":   "url.file://" + origin.path("home") + "/.git.insteadOf",
				"GIT_CONFIG_VALUE_0": "https://github.com/osvaldoandrade/codeq.git",
			})
			box.script(posix, "install.sh").requireStatus(t, 0)
			box.requireInstalled(want)
		})
	}
}

func TestInstallerRejectsAWrongMode(t *testing.T) {
	t.Parallel()
	box := newInstall(t)
	box.env["CODEQ_INSTALL_MODE"] = "fast"
	got := box.script(posix, "install.sh")
	got.requireStatus(t, 1)
	requireContains(t, got.stderr, "auto, binary, source (got 'fast')")
	box.requireInstalled(oldBinary)
}

func TestInstallerTellsHowToFindTheProgram(t *testing.T) {
	t.Parallel()
	box := newInstall(t)
	box.env["SHELL"] = "/bin/zsh"
	for range 2 { // the second time the line is there
		got := box.script(posix, "install.sh")
		got.requireStatus(t, 0)
		requireContains(t, got.stdout, "is not in PATH", `export PATH="`+box.path("target")+`:$PATH"`)
	}
	for _, profile := range []string{"home/.profile", "home/.zprofile"} {
		if n := strings.Count(box.read(profile), box.path("target")); n != 1 {
			t.Errorf("%s names the install directory %d times, want once", profile, n)
		}
	}

	box = newInstall(t)
	box.env["CODEQ_INSTALL_NO_PROFILE"] = "1"
	box.script(posix, "install.sh").requireStatus(t, 0)
	if got := box.files("home"); len(got) != 0 {
		t.Errorf("the home directory holds %q although profiles were to be left alone", got)
	}
}

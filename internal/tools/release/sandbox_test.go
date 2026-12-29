//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// inCI reports whether the tests run in a workflow, where a program that the
// tests need has to be there. Elsewhere its tests are skipped.
func inCI() bool { return os.Getenv("CI") != "" }

// needProgram returns the absolute path of a program of the machine.
func needProgram(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	switch {
	case err == nil:
		return path
	case inCI():
		t.Fatalf("%s is needed in CI: %v", name, err)
	default:
		t.Skipf("%s is not installed", name)
	}
	return ""
}

// posix is the shell for the cases that one shell is enough for.
const posix = "/bin/sh"

// shells returns the paths of the shells that "sh" means on most systems, as far
// as this machine has them: bash on macOS, dash on Debian and Ubuntu. The one of
// Alpine, busybox, is left out: a busybox can run programs of its own in place
// of those in PATH, and then nothing can stand in for them.
func shells(t *testing.T) map[string]string {
	t.Helper()
	found := make(map[string]string)
	for _, name := range []string{"bash", "dash"} {
		path, err := exec.LookPath(name)
		if err == nil {
			found[name] = path
		} else if inCI() {
			t.Fatalf("%s is needed in CI: %v", name, err)
		}
	}
	if len(found) == 0 {
		found["sh"] = posix
	}
	return found
}

// sandbox is a directory in which a script of the repository runs. The script
// finds only the programs that the sandbox was given, and it has only the
// variables of env.
//
// The programs are links, to those of the machine or to the stand-ins in
// testdata/bin. A stand-in is called by the name of a real program, so one
// that looked for the real program by that name would find itself, and start
// itself again until the machine has no process left. Three things rule that
// out: a stand-in gets the absolute paths of the programs it needs from here
// and has no PATH to find others in, it stops when another stand-in started
// it, and run bounds the time of the whole process group.
//
// The stand-ins are files of the repository because macOS examines every new
// program before it runs, which takes half a second each time.
type sandbox struct {
	t    *testing.T
	root string
	env  map[string]string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	// Without symlinks, so that a path compares equal to what a script prints.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	box := &sandbox{t: t, root: root}
	for _, dir := range []string{"bin", "real", "tmp", "home"} {
		if err := os.Mkdir(box.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	box.env = map[string]string{
		"PATH":    box.path("bin"),
		"HOME":    box.path("home"),
		"TMPDIR":  box.path("tmp"),
		"SANDBOX": root,
		// What the stand-ins need of the machine.
		"MACHINE_PATH": os.Getenv("PATH"),
		"REAL_CAT":     needProgram(t, "cat"),
		"REAL_CHMOD":   needProgram(t, "chmod"),
		"REAL_CP":      needProgram(t, "cp"),
		"REAL_HEAD":    needProgram(t, "head"),
		"REAL_MKDIR":   needProgram(t, "mkdir"),
	}
	box.write("log", "")
	return box
}

func (s *sandbox) path(elem ...string) string {
	return filepath.Join(append([]string{s.root}, elem...)...)
}

// write puts a file into the sandbox.
func (s *sandbox) write(name, content string) {
	s.t.Helper()
	path := s.path(filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sandbox) read(name string) string {
	s.t.Helper()
	data, err := os.ReadFile(s.path(filepath.FromSlash(name)))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(data)
}

// remove deletes a file of the sandbox, if it is there.
func (s *sandbox) remove(name string) {
	s.t.Helper()
	if err := os.Remove(s.path(filepath.FromSlash(name))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.t.Fatal(err)
	}
}

// calls returns what the stand-ins wrote to the log.
func (s *sandbox) calls() []string {
	s.t.Helper()
	content := strings.TrimSuffix(s.read("log"), "\n")
	if content == "" {
		return nil
	}
	return strings.Split(content, "\n")
}

// link puts a program, given by its absolute path, on the PATH of the sandbox.
func (s *sandbox) link(name, program string) {
	s.t.Helper()
	if !filepath.IsAbs(program) {
		s.t.Fatalf("%s is not an absolute path", program)
	}
	s.remove("bin/" + name)
	if err := os.Symlink(program, s.path("bin", name)); err != nil {
		s.t.Fatal(err)
	}
}

// standIn puts a program of testdata/bin on the PATH of the sandbox.
func (s *sandbox) standIn(name, program string) {
	s.t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", "bin", program))
	if err != nil {
		s.t.Fatal(err)
	}
	s.link(name, path)
}

// machine puts programs of the machine on the PATH of the sandbox.
func (s *sandbox) machine(names ...string) {
	s.t.Helper()
	for _, name := range names {
		path := needProgram(s.t, name)
		if isScript(s.t, path) {
			s.write("real/"+name, path+"\n")
			s.standIn(name, "real")
		} else {
			s.link(name, path)
		}
	}
}

func isScript(t *testing.T, path string) bool {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	start := make([]byte, 2)
	if _, err := io.ReadFull(file, start); err != nil {
		t.Fatal(err)
	}
	return string(start) == "#!"
}

// outcome is what a command left behind.
type outcome struct {
	status int
	stdout string
	stderr string
}

// commandTimeout ends a script that hangs. It is far more than one needs: in a new
// checkout, whose programs macOS examines one by one, and on a machine that is busy
// with other things, a script has taken more than a minute.
const commandTimeout = 4 * time.Minute

// run starts a command in the root of the sandbox. The command leads a process
// group of its own, and the whole group is killed when the command has ended,
// when it takes too long and when the test ends early, so nothing that a test
// starts outlives it.
func (s *sandbox) run(stdin io.Reader, command ...string) outcome {
	s.t.Helper()
	limit := time.Now().Add(commandTimeout)
	// Before the test binary runs into its own timeout, which cleans nothing up.
	if end, ok := s.t.Deadline(); ok && end.Add(-10*time.Second).Before(limit) {
		limit = end.Add(-10 * time.Second)
	}
	ctx, cancel := context.WithDeadline(s.t.Context(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	killGroup := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = killGroup
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = s.root
	cmd.Stdin = stdin
	for name, value := range s.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = killGroup() }() // an error means that nothing is left
	err := cmd.Wait()
	if ctx.Err() != nil {
		s.t.Fatalf("%q did not end in time\nstdout:\n%s\nstderr:\n%s", command, stdout.String(), stderr.String())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		s.t.Fatal(err)
	}
	return outcome{status: cmd.ProcessState.ExitCode(), stdout: stdout.String(), stderr: stderr.String()}
}

// script runs a script of the repository with a shell.
func (s *sandbox) script(shell, path string, args ...string) outcome {
	s.t.Helper()
	return s.run(nil, append([]string{shell, shipped.Path(filepath.FromSlash(path))}, args...)...)
}

// git runs the git of the machine in a directory of the sandbox and returns
// what it prints.
func (s *sandbox) git(dir string, args ...string) string {
	s.t.Helper()
	got := s.run(nil, append([]string{
		needProgram(s.t, "git"), "-C", s.path(dir),
		"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main",
	}, args...)...)
	got.requireStatus(s.t, 0)
	return strings.TrimSpace(got.stdout)
}

// commit records all that is in a repository of the sandbox.
func (s *sandbox) commit(dir, message string) string {
	s.t.Helper()
	s.git(dir, "add", ".")
	s.git(dir, "commit", "--quiet", "--allow-empty", "-m", message)
	return s.git(dir, "rev-parse", "HEAD")
}

// files lists the files and directories below a directory of the sandbox.
func (s *sandbox) files(dir string) []string {
	s.t.Helper()
	var names []string
	err := fs.WalkDir(os.DirFS(s.path(dir)), ".", func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != "." {
			names = append(names, path)
		}
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return names
}

// requireStatus fails the test when the command ended with another status.
func (o outcome) requireStatus(t *testing.T, status int) {
	t.Helper()
	if o.status != status {
		t.Fatalf("status %d, want %d\nstdout:\n%s\nstderr:\n%s", o.status, status, o.stdout, o.stderr)
	}
}

// Every stand-in is given itself as the program that it needs, which is what a
// lookup by name in the PATH of a sandbox would give it.
func TestStandInsDoNotStartThemselves(t *testing.T) {
	t.Parallel()
	standIns, err := os.ReadDir(filepath.Join("testdata", "bin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range standIns {
		name := entry.Name()
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			box := newSandbox(t)
			box.standIn(name, name)
			self := box.path("bin", name)
			box.write("real/"+name, self+"\n")
			for variable := range box.env {
				if strings.HasPrefix(variable, "REAL_") {
					box.env[variable] = self
				}
			}
			box.env["MACHINE_PATH"] = box.path("bin")
			box.env["DURING_COPY"] = "disk full"
			box.write("web/example.com/file", "")
			got := box.run(nil, self, "https://example.com/file", "-o", box.path("out"), "-O", box.path("out"))
			if got.status == 0 && strings.Contains(got.stderr, "started by a stand-in") {
				t.Errorf("%s hides that it started itself:\n%s", name, got.stderr)
			}

			box.env["IN_STAND_IN"] = "1"
			got = box.run(nil, self)
			got.requireStatus(t, 125)
			requireContains(t, got.stderr, "started by a stand-in")
		})
	}
}

// What a command leaves running in the background ends with it.
func TestRunLeavesNoProcessBehind(t *testing.T) {
	t.Parallel()
	box := newSandbox(t)
	got := box.run(nil, "/bin/sh", "-c", needProgram(t, "sleep")+` 600 >/dev/null 2>&1 & echo "$!"`)
	got.requireStatus(t, 0)
	pid := strings.TrimSpace(got.stdout)
	ps := needProgram(t, "ps")
	wait.Until(t, wait.DefaultTimeout, "the end of process "+pid, func() bool {
		state := strings.TrimSpace(box.run(nil, ps, "-o", "stat=", "-p", pid).stdout)
		return state == "" || strings.HasPrefix(state, "Z") // killed, and listed until init collects it
	})
}

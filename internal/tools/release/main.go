// Command release does the steps of a release that need more than a line of
// shell. The workflows cut-release.yml and release.yml call it; CONTRIBUTING.md
// ("Cutting a release") describes the whole run.
//
//	release long-tests --commit <sha> --ref <ref> [--tag <tag> | --urgent <reason>]
//	release ci         --commit <sha> [--start <ref>]
//	release image      --commit <sha> --tag <tag> --image <name>
//	release draft      --commit <sha> --tag <tag> --dir <directory> <notes.md
//	release publish    --commit <sha> --tag <tag> --image <name> --digest <digest>
//
// long-tests fails unless the tests that take hours have passed on the commit, or
// a reason is given why the release does not wait for them; with a tag, it looks
// for the reason in the message of the tag. ci waits until the CI workflow is green
// on the commit. image looks for the image that an earlier run has published for
// the version. draft creates the draft of the GitHub release, with every file of
// the directory attached. publish gives the image its tags and publishes the draft.
//
// Every command can run again after a failure, its own or that of a later step:
// it looks at what is there and does the rest.
//
// What a later step of the workflow needs goes to the standard output as
// name=value, the format of $GITHUB_OUTPUT; messages go to the standard error.
// What long-tests writes to the standard output is for $GITHUB_STEP_SUMMARY.
// The environment is that of a workflow: GITHUB_REPOSITORY, GITHUB_API_URL,
// GITHUB_ACTOR, and GITHUB_TOKEN with the permissions of the job.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const usage = `usage: release <command> [flags]

  long-tests  fail unless the long tests have passed on a commit (--commit, --ref, --tag, --urgent)
  ci          wait until CI is green on a commit (--commit, --start)
  image       print the digest of the published image of a version (--commit, --tag, --image)
  draft       create or complete the draft of a release (--commit, --tag, --dir; its text on stdin)
  publish     publish the image and the draft of a release (--commit, --tag, --image, --digest)
`

// Exit statuses.
const (
	exitOK     = 0
	exitFailed = 1 // the release cannot go on
	exitUsage  = 2 // the command line is wrong
)

// The flags that say what the release is.
const (
	flagCommit = "commit"
	flagRef    = "ref"
	flagTag    = "tag"
	flagImage  = "image"
	flagDigest = "digest"
	flagDir    = "dir"
	flagUrgent = "urgent"
)

// usageError is a mistake in the command line.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

// options is the parsed command line of one command.
type options struct {
	commit  string
	ref     string // the branch or the tag that names the commit
	version version
	image   string // the name of the image, with its registry
	digest  string
	dir     string
	urgent  string // why the release does not wait for the long tests
	start   string // the ref on which ci starts the CI workflow

	wait  time.Duration // how long ci waits for a result
	grace time.Duration // how long CI may take to start
	poll  time.Duration // the time between two looks at CI
}

// environment is what a command works with.
type environment struct {
	github   *github
	registry *registry
	stdin    io.Reader
	stdout   io.Writer // for the workflow
	log      io.Writer // for people
}

// command is one subcommand and the flags it needs.
type command struct {
	needs []string
	run   func(ctx context.Context, env *environment, opts options) error
}

// The commands.
const (
	commandLongTests = "long-tests"
	commandCI        = "ci"
	commandImage     = "image"
	commandDraft     = "draft"
	commandPublish   = "publish"
)

var commands = map[string]command{
	commandLongTests: {needs: []string{flagCommit, flagRef}, run: requireLongTests},
	commandCI:        {needs: []string{flagCommit}, run: requireCI},
	commandImage:     {needs: []string{flagCommit, flagTag, flagImage}, run: findImage},
	commandDraft:     {needs: []string{flagCommit, flagTag, flagDir}, run: draftRelease},
	commandPublish:   {needs: []string{flagCommit, flagTag, flagImage, flagDigest}, run: publishRelease},
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The longest request sends one file of a release.
	client := &http.Client{Timeout: 10 * time.Minute}
	status := run(ctx, os.Args[1:], os.Getenv, web{client: client, pause: 2 * time.Second}, os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(status)
}

// run executes one command and returns the exit status of the process. A
// failure is reported on stderr, one line per problem.
func run(ctx context.Context, args []string, getenv func(string) string, conn web, stdin io.Reader, stdout, stderr io.Writer) int {
	err := dispatch(ctx, args, getenv, conn, &environment{stdin: stdin, stdout: stdout, log: stderr})
	var wrongUsage *usageError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(stdout, usage)
		return exitOK
	case errors.As(err, &wrongUsage):
		fmt.Fprintf(stderr, "release: %v\n%s", err, usage)
		return exitUsage
	default:
		for line := range strings.SplitSeq(err.Error(), "\n") {
			fmt.Fprintln(stderr, "release:", line)
		}
		return exitFailed
	}
}

func dispatch(ctx context.Context, args []string, getenv func(string) string, conn web, env *environment) error {
	if len(args) == 0 {
		return &usageError{msg: "no command given"}
	}
	if name := strings.TrimLeft(args[0], "-"); name == "help" || name == "h" {
		return flag.ErrHelp
	}
	cmd, known := commands[args[0]]
	if !known {
		return &usageError{msg: fmt.Sprintf("unknown command %q", args[0])}
	}
	opts, err := parseOptions(cmd, args[1:])
	if err != nil {
		return err
	}
	env.github = &github{web: conn, api: getenv("GITHUB_API_URL"), repo: getenv("GITHUB_REPOSITORY"), token: getenv("GITHUB_TOKEN")}
	if env.github.api == "" {
		env.github.api = "https://api.github.com"
	}
	if env.github.repo == "" {
		return &usageError{msg: "GITHUB_REPOSITORY is not set (owner/name)"}
	}
	if opts.image != "" {
		host, name, _ := strings.Cut(opts.image, "/")
		env.registry = &registry{web: conn, url: "https://" + host, name: name, user: getenv("GITHUB_ACTOR"), password: getenv("GITHUB_TOKEN")}
	}
	return cmd.run(ctx, env, opts)
}

// The form of what goes into a request.
var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	imagePattern  = regexp.MustCompile(`^[a-z0-9.-]+\.[a-z]+(/[a-z0-9._-]+)+$`)
	// A reason is one line, because it becomes one in the message of the tag.
	urgentPattern = regexp.MustCompile(`^([^\s\pC]([^\pC]*[^\s\pC])?)?$`)
)

func parseOptions(cmd command, args []string) (options, error) {
	var opts options
	var tag string
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // run reports the error, with the usage text
	flags.StringVar(&opts.commit, flagCommit, "", "")
	flags.StringVar(&opts.ref, flagRef, "", "")
	flags.StringVar(&tag, flagTag, "", "")
	flags.StringVar(&opts.image, flagImage, "", "")
	flags.StringVar(&opts.digest, flagDigest, "", "")
	flags.StringVar(&opts.dir, flagDir, "", "")
	flags.StringVar(&opts.urgent, flagUrgent, "", "")
	flags.StringVar(&opts.start, "start", "", "")
	flags.DurationVar(&opts.wait, "wait", time.Hour, "")
	flags.DurationVar(&opts.grace, "grace", 2*time.Minute, "")
	flags.DurationVar(&opts.poll, "poll", 20*time.Second, "")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, err
		}
		return opts, &usageError{msg: err.Error()}
	}
	if flags.NArg() > 0 {
		return opts, &usageError{msg: fmt.Sprintf("unexpected argument %q", flags.Arg(0))}
	}
	opts.version, _ = parseTag(tag)
	valid := map[string]bool{
		flagCommit: commitPattern.MatchString(opts.commit),
		flagRef:    opts.ref != "",
		flagTag:    opts.version.tag != "",
		flagImage:  imagePattern.MatchString(opts.image),
		flagDigest: digestPattern.MatchString(opts.digest),
		flagDir:    opts.dir != "",
		flagUrgent: urgentPattern.MatchString(opts.urgent),
	}
	wanted := slices.Clone(cmd.needs)
	flags.Visit(func(f *flag.Flag) { wanted = append(wanted, f.Name) })
	for _, name := range wanted {
		if ok, checked := valid[name]; checked && !ok {
			return opts, &usageError{msg: fmt.Sprintf("--%s is missing or malformed: %q", name, flags.Lookup(name).Value)}
		}
	}
	return opts, nil
}

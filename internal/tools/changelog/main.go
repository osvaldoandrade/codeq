// Command changelog keeps the release notes of codeQ. Pull requests add one
// fragment each under changelog.d instead of editing CHANGELOG.md, so those
// that land in parallel do not conflict; this command turns the fragments
// into the notes of a release.
//
//	changelog check
//	changelog api <version> --report <file>
//	changelog release <version> [--date YYYY-MM-DD]
//	changelog notes <version>
//
// check validates the fragments. api reads what oasdiff found in the OpenAPI
// document since the release of that version, and fails when something breaks
// clients and no fragment says so. release moves the fragments into a new section
// of CHANGELOG.md and of UPGRADING.md, deletes them, and gives the Helm chart the
// version of the release. The section of a final release, x.y.z, also takes over
// those of its candidates, x.y.z-rc.n. notes prints the CHANGELOG.md section of
// one release, which the release workflow publishes as the body of the GitHub
// release.
//
// Every command takes --dir, the repository root (default ".").
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"
)

const usage = `usage: changelog <command> [--dir <repository root>]

  check                                  validate the fragments in changelog.d
  api <version> --report <file>          check that the changes of the HTTP API since a release that break clients are announced
  release <version> [--date YYYY-MM-DD]  move the fragments into CHANGELOG.md and UPGRADING.md, and set the version of the chart
  notes <version>                        print the CHANGELOG.md section of a release

A version is x.y.z or x.y.z-rc.n; the leading "v" of a tag is accepted. The section
of x.y.z takes over those of its candidates x.y.z-rc.n.
`

// Exit statuses.
const (
	exitOK     = 0
	exitFailed = 1 // the repository is not in the state the command needs
	exitUsage  = 2 // the command line is wrong
)

// dateLayout is the date of a release heading, as in Keep a Changelog.
const dateLayout = "2006-01-02"

// dateFlag is the flag of release that sets that date.
const dateFlag = "date"

// reportFlag is the flag of api that names the report of oasdiff.
const reportFlag = "report"

// versionPattern is the rule the Cut Release workflow applies to its input.
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)

// usageError is a mistake in the command line, not in the repository.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

// options is the parsed command line of one command.
type options struct {
	dir     string
	version string // without the leading "v"; empty for check
	date    string // YYYY-MM-DD; set for release only
	report  string // a path below dir; set for api only
}

// command is one subcommand and the arguments it takes.
type command struct {
	takesVersion bool
	takesDate    bool
	takesReport  bool
	run          func(repo *os.Root, opts options, stdout io.Writer) error
}

// The commands.
const (
	commandCheck   = "check"
	commandAPI     = "api"
	commandRelease = "release"
	commandNotes   = "notes"
)

var commands = map[string]command{
	commandCheck:   {run: check},
	commandAPI:     {takesVersion: true, takesReport: true, run: api},
	commandRelease: {takesVersion: true, takesDate: true, run: release},
	commandNotes:   {takesVersion: true, run: notes},
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, time.Now))
}

// run executes one command and returns the exit status of the process. A
// failure is reported on stderr, one line per problem.
func run(args []string, stdout, stderr io.Writer, now func() time.Time) int {
	err := dispatch(args, stdout, now)
	var wrongUsage *usageError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(stdout, usage)
		return exitOK
	case errors.As(err, &wrongUsage):
		fmt.Fprintf(stderr, "changelog: %v\n%s", err, usage)
		return exitUsage
	default:
		for line := range strings.SplitSeq(err.Error(), "\n") {
			fmt.Fprintln(stderr, "changelog:", line)
		}
		return exitFailed
	}
}

func dispatch(args []string, stdout io.Writer, now func() time.Time) error {
	if len(args) == 0 {
		return &usageError{msg: "no command given"}
	}
	name := args[0]
	if name == "help" || name == "-h" || name == "--help" {
		return flag.ErrHelp
	}
	cmd, known := commands[name]
	if !known {
		return &usageError{msg: fmt.Sprintf("unknown command %q", name)}
	}
	opts, err := parseOptions(name, cmd, args[1:], now)
	if err != nil {
		return err
	}
	// Every path the command touches is resolved inside the repository root.
	repo, err := os.OpenRoot(opts.dir)
	if err != nil {
		return missingFileHint(err)
	}
	defer repo.Close()
	return missingFileHint(cmd.run(repo, opts, stdout))
}

// missingFileHint adds the usual cause to an error about a missing file:
// the command was not pointed at the repository root.
func missingFileHint(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w (is --dir the repository root?)", err)
	}
	return err
}

// parseOptions reads the flags and the version of one command.
func parseOptions(name string, cmd command, args []string, now func() time.Time) (options, error) {
	var opts options
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard) // run reports the error together with the usage
	flags.StringVar(&opts.dir, "dir", ".", "repository root")
	if cmd.takesDate {
		flags.StringVar(&opts.date, dateFlag, "", "release date, YYYY-MM-DD (default: today)")
	}
	if cmd.takesReport {
		flags.StringVar(&opts.report, reportFlag, "", "what oasdiff found, in JSON")
	}
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options{}, err
		}
		return options{}, &usageError{msg: err.Error()}
	}
	if cmd.takesVersion {
		if len(positional) != 1 {
			return options{}, &usageError{msg: name + " takes one version"}
		}
		if opts.version, err = parseVersion(positional[0]); err != nil {
			return options{}, err
		}
	} else if len(positional) != 0 {
		return options{}, &usageError{msg: name + " takes no argument"}
	}
	if cmd.takesReport && opts.report == "" {
		return options{}, &usageError{msg: name + " needs --" + reportFlag}
	}
	if cmd.takesDate {
		if opts.date, err = releaseDate(flags, opts.date, now); err != nil {
			return options{}, err
		}
	}
	return opts, nil
}

// parseInterleaved parses flags written before or after the positional
// arguments. The flag package alone stops at the first positional one, which
// would leave "release 1.2.3 --date ..." with an unread flag.
func parseInterleaved(flags *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		if flags.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, flags.Arg(0))
		args = flags.Args()[1:]
	}
}

// parseVersion accepts the version with or without the "v" of its git tag,
// so that "0.5.16" and "v0.5.16" name the same section.
func parseVersion(arg string) (string, error) {
	version := strings.TrimPrefix(arg, "v")
	if !versionPattern.MatchString(version) {
		return "", &usageError{msg: fmt.Sprintf("version %q is not x.y.z or x.y.z-rc.n", arg)}
	}
	return version, nil
}

// releaseDate validates the date given on the command line, or returns today
// when the flag is absent. A flag given with no value is a mistake, not today.
func releaseDate(flags *flag.FlagSet, date string, now func() time.Time) (string, error) {
	given := false
	flags.Visit(func(f *flag.Flag) { given = given || f.Name == dateFlag })
	if !given {
		return now().Format(dateLayout), nil
	}
	if _, err := time.Parse(dateLayout, date); err != nil {
		return "", &usageError{msg: fmt.Sprintf("date %q is not YYYY-MM-DD", date)}
	}
	return date, nil
}

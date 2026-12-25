package server

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	bootstrap "github.com/osvaldoandrade/codeq/internal/bootstrap/server"
)

// The exit statuses of a server binary.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

const usage = `Usage: %[1]s [--validate]
       %[1]s restore --from <file> --data-dir <directory>

Serves codeQ. The configuration is the YAML file that CODEQ_CONFIG_PATH names,
if it is set, overridden by environment variables.

  --validate   check the configuration and exit: print it with its secrets
               masked, or print every error in it and exit with status 1;
               a deprecated setting is only a warning

  restore      write the data directory of a node from a backup and exit; see
               %[1]s restore --help
`

// Main is the main function of a server binary: cmd/server is a call to it.
// It serves until the process is told to stop (see Run) or, with --validate,
// checks the configuration (see Validate) or, with restore, writes the data
// directory of a node from a backup (docs/recovery.md). Then it exits: with
// status 0, 1 when what it did has failed, or 2 when the command line has
// something else in it. Every error is one line on the standard error, and so
// is every deprecated setting that --validate finds. The server logs those when
// it starts.
func Main(opts ...Option) {
	os.Exit(command(context.Background(), os.Args, os.Stdout, os.Stderr, opts...))
}

// command runs the command line args, its first element the program, and
// returns the exit status.
func command(ctx context.Context, args []string, stdout, stderr io.Writer, opts ...Option) int {
	program := filepath.Base(args[0])
	if len(args) > 1 && args[1] == restoreName {
		return restoreCommand(ctx, program, args[2:], stdout, stderr)
	}
	flags := flag.NewFlagSet(program, flag.ContinueOnError)
	validate := flags.Bool("validate", false, "")
	if status, ok := parse(flags, args[1:], usage, stderr); !ok {
		return status
	}
	run := func() error { return Run(ctx, opts...) }
	if *validate {
		run = func() error { return newOptions(opts).validate(stdout, stderr) }
	}
	return outcome(run(), stderr)
}

// parse reads the flags of a command that takes nothing else. When the command
// is not to run, ok is false and status is the one to exit with.
func parse(flags *flag.FlagSet, args []string, usage string, stderr io.Writer) (status int, ok bool) {
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintf(stderr, usage, strings.Fields(flags.Name())[0]) }
	switch err := flags.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return exitOK, false
	case err != nil:
		return exitUsage, false
	case flags.NArg() > 0:
		return misused(flags, "unexpected argument: "+flags.Arg(0)), false
	}
	return exitOK, true
}

// misused says what is wrong with a command line and how it should be, and
// returns the exit status.
func misused(flags *flag.FlagSet, problem string) int {
	fmt.Fprintln(flags.Output(), problem)
	flags.Usage()
	return exitUsage
}

// outcome reports the error of a command, if there is one, and returns the exit
// status.
func outcome(err error, stderr io.Writer) int {
	if err == nil {
		return exitOK
	}
	for line := range strings.SplitSeq(err.Error(), "\n") {
		fmt.Fprintln(stderr, "[ERROR]", line)
	}
	return exitFailed
}

// Validate checks the configuration that Run with the same options would
// serve and writes it to w as YAML, every setting with its effective value
// and the secrets masked. It refuses what Run would refuse because of the
// configuration alone, and it opens nothing: no store, no port, no directory.
// What it accepts can still fail to start for a reason outside the
// configuration, such as a port in use.
//
// The certificates that the configuration names are read, and one that Run
// could not use is refused. A certificate that is not there is accepted, since
// a configuration is often checked on another machine than the one that will
// serve it, and so is one that has expired, which Run would replace as soon as
// there is a new one.
//
// When the configuration is invalid nothing is written, and the error joins
// everything that is wrong with it, one line each. A deprecated setting is no
// error, and neither is a rate limit without one of its numbers. Validate does
// not mention them; config.Config.Deprecations and
// config.RateLimitConfig.Incomplete do.
func Validate(w io.Writer, opts ...Option) error {
	return newOptions(opts).validate(w, io.Discard)
}

// validate is Validate, and writes to warnings a line about each deprecated
// setting, each rate limit that limits nothing, and each certificate that was
// not there or has expired, whether the configuration is valid or not.
func (o *options) validate(w, warnings io.Writer) error {
	cfg, err := o.config()
	if cfg != nil {
		for _, d := range cfg.Deprecations() {
			fmt.Fprintln(warnings, "[WARN]", d.Message)
		}
		for _, limit := range cfg.RateLimit.Incomplete() {
			fmt.Fprintln(warnings, "[WARN]", limit)
		}
		notes, unusable := bootstrap.CheckCertificates(cfg)
		for _, note := range notes {
			fmt.Fprintln(warnings, "[WARN]", note)
		}
		err = errors.Join(err, bootstrap.CheckConfig(cfg, o.applicationOptions()...), unusable)
	}
	if err != nil {
		return err
	}
	masked, err := cfg.MaskedYAML()
	if err != nil {
		return err
	}
	_, err = w.Write(masked)
	return err
}

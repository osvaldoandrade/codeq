// Package cli implements the codeq command-line client: the command tree, what the
// commands print, and the profiles that keep the settings of a user. The clients in pkg/
// talk to the server.
package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

func init() {
	cobra.AddTemplateFunc("indented", func(text string) string { return "  " + strings.ReplaceAll(text, "\n", "\n  ") })
}

// Execute runs the command of os.Args and exits non-zero when it fails.
func Execute() {
	root, a := newRootCmd()
	if cmd, err := root.ExecuteC(); err != nil {
		a.report(cmd, err)
		os.Exit(1)
	}
}

// report prints why cmd has failed.
func (a *app) report(cmd *cobra.Command, err error) {
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), a.err("[ERROR]"), err)
	if !a.begun {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Run '%s --help' for usage.\n", cmd.CommandPath())
	}
}

// newRootCmd builds the command tree.
func newRootCmd() (*cobra.Command, *app) {
	a := &app{ui: newUI(), somebodyAnswers: somebodyAnswers, pause: repeatAfter, open: (*tlsSettings).transport}
	root := &cobra.Command{
		Use:   program,
		Short: "Command line of codeQ, a durable task queue",
		Long: "The command line of codeQ, a durable task queue.\n\n" +
			"A setting comes from its flag, from its variable, or from the profile that codeq init and\n" +
			"codeq auth keep in ~/.codeq/config.yaml, in this order. CODEQ_CONFIG_DIR names another directory.\n\n" +
			"A command ends with the exit status 0 when it has done what it says, and with 1 when it has not.",
		Example: "codeq init\n" +
			"codeq task create --event render_video --payload '{\"jobId\":500}'\n" +
			"codeq queue list",
		// A non-empty Version makes cobra add the --version flag.
		Version:           buildinfo.Get().String(),
		SilenceUsage:      true,
		SilenceErrors:     true, // report prints them
		PersistentPreRunE: a.begin,
	}
	root.SetVersionTemplate(versionTemplate)
	root.SetUsageTemplate(strings.NewReplacer(
		// The help of a group is about the commands in it.
		"{{if .Runnable}}", "{{if and .Runnable (not .HasAvailableSubCommands)}}",
		"{{.Example}}", "{{indented .Example}}",
	).Replace(root.UsageTemplate()))
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return withoutValue(err) })
	a.addSettings(root)
	root.AddCommand(
		a.taskCmd(), a.queueCmd(), a.dlqCmd(), a.callbackCmd(),
		a.topicCmd(), a.scheduleCmd(), a.applyCmd(),
		a.auditCmd(), a.clusterCmd(), adminCmd(&a.baseURL, &a.producerToken, &a.workerToken, &a.role, &a.tls), a.workerCmd(),
		a.initCmd(), a.authCmd(), a.installCmd(), a.versionCmd(),
	)
	return root, a
}

// withoutValue returns the error of a flag that does not exist without the value that it
// was given. That can be a token, behind a flag that is misspelled.
func withoutValue(err error) error {
	var wrong *pflag.InvalidValueError
	if errors.As(err, &wrong) {
		return err // of a flag that exists, and none of those holds a token
	}
	text, _, _ := strings.Cut(err.Error(), "=")
	return errors.New(text)
}

// begin prepares a command. Until it has begun, an error is about the command line.
func (a *app) begin(cmd *cobra.Command, _ []string) error {
	if err := cmd.ValidateRequiredFlags(); err != nil {
		return err
	}
	if err := cmd.ValidateFlagGroups(); err != nil {
		return err
	}
	a.begun = true
	cfg, path, err := loadConfig()
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s the profiles are not used, because %s cannot be read: %v\n", a.warn("[WARN]"), path, err)
	}
	a.settle(cmd, cfg)
	return nil
}

// group returns a command that has others, and does nothing without them but to show its
// help.
func group(cmd *cobra.Command, commands ...*cobra.Command) *cobra.Command {
	cmd.SuggestionsMinimumDistance = 2
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return nil
		}
		text := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
		if similar := cmd.SuggestionsFor(args[0]); len(similar) > 0 {
			text += "\n\nDid you mean this?\n\t" + strings.Join(similar, "\n\t") + "\n"
		}
		return errors.New(text)
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	cmd.AddCommand(commands...)
	return cmd
}

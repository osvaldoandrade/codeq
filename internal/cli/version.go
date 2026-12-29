package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

// versionTemplate is what `codeq --version` prints. `codeq version` prints
// the same line.
const versionTemplate = "codeq version {{.Version}}\n"

// versionCmd prints the build of this binary: version, commit, build time
// and Go version. It exists next to the --version flag for those who look
// for a subcommand first.
func (a *app) versionCmd() *cobra.Command {
	var server bool
	ask := a.online(func(c *conn, _ []string) error {
		if _, err := c.api.Version(c.within(answerIn)); err != nil {
			return err
		}
		return c.printFields(nil)
	})
	cmd := &cobra.Command{
		Use:     "version",
		Short:   "Print the version of this command line, or that of the server",
		Example: "codeq version --server",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if server {
				return ask(cmd, args)
			}
			if f := formatOf(cmd); f != "" {
				return f.printOwn(cmd.OutOrStdout(), buildinfo.Get())
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "codeq version %s\n", cmd.Root().Version)
			return err
		},
	}
	cmd.Flags().BoolVar(&server, "server", false, "Ask the server which version it runs")
	return printsOwn(cmd, "one line, and a table with --server")
}

package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// versionTemplate is what `codeq --version` prints. `codeq version` prints
// the same line.
const versionTemplate = "codeq version {{.Version}}\n"

// versionCmd prints the build of this binary: version, commit, build time
// and Go version. It exists next to the --version flag for those who look
// for a subcommand first.
func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version, commit and build time of this binary",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "codeq version %s\n", cmd.Root().Version)
			return err
		},
	}
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/internal/archive"
)

// adminCmd has the commands that concern a whole installation.
func (a *app) adminCmd() *cobra.Command {
	return group(&cobra.Command{Use: nameAdmin, Short: "Backup of an installation"}, a.adminBackupCmd())
}

// standardOutput stands for the standard output where a file is named.
const standardOutput = "-"

func (a *app) adminBackupCmd() *cobra.Command {
	var (
		output, verify string
		force          bool
	)
	take := a.online(func(c *conn, _ []string) error {
		if output == standardOutput {
			return c.printBackup()
		}
		m, err := c.saveBackup(output, force)
		if err != nil {
			return err
		}
		return describeBackup(c.stdout, output, m)
	})
	cmd := &cobra.Command{
		Use:   nameBackup,
		Short: "Take a backup of a running cluster, or check one",
		Long: "Takes a backup of everything the cluster stores while it serves tasks, and checks it.\n\n" +
			"The token needs the scope codeq:operator, and every member takes the request. One node has to lead every\n" +
			"shard. The nodes see to that some seconds after an election, and codeq cluster transfer does it at once.\n\n" +
			"The backup holds every payload and result, the URLs of the webhooks with the credentials in them, and the\n" +
			"record of who changed what, and it is not encrypted. The file is created for its owner alone. Protect it, and\n" +
			"every copy of it, as you protect the data directory.\n\n" +
			"codeq-server restore makes a new cluster from a backup, see docs/recovery.md.",
		Example: "codeq admin backup -o codeq.tar\n" +
			"codeq admin backup -o - | gpg --encrypt --recipient ops@example.com > codeq.tar.gpg\n" +
			"codeq admin backup --verify codeq.tar",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if verify != "" {
				return checkBackup(ctx, cmd.OutOrStdout(), verify)
			}
			cmd.SetContext(ctx)
			return take(cmd, args)
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "File to write the backup to, or - for the standard output")
	cmd.Flags().BoolVar(&force, "force", false, "Replace the file if there is one")
	cmd.Flags().StringVar(&verify, "verify", "", "Take no backup and check this one, without a server")
	cmd.MarkFlagsOneRequired("output", "verify")
	cmd.MarkFlagsMutuallyExclusive("output", "verify")
	cmd.MarkFlagsMutuallyExclusive("force", "verify")
	return cmd
}

// checkBackup reads the backup in the file at path to its end.
func checkBackup(ctx context.Context, out io.Writer, path string) error {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	m, err := archive.Verify(ctx, file)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return describeBackup(out, path, m)
}

// printBackup writes a backup to the standard output. Whoever reads that has all of it
// before the check ends, so the exit status of the command belongs to the backup.
func (c *conn) printBackup() error {
	if terminal(c.stdout) != nil {
		return errors.New("a backup is nothing for a terminal: name a file, or send the output to a program")
	}
	m, err := c.passOn(c.stdout)
	if err != nil {
		return err
	}
	return describeBackup(c.stderr, "standard output", m)
}

// describeBackup says what a backup holds.
func describeBackup(out io.Writer, name string, m archive.Manifest) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(table, "backup\t%s\n", name)
	_, _ = fmt.Fprintf(table, "taken\t%s\n", m.CapturedAt().Format(time.RFC3339))
	_, _ = fmt.Fprintf(table, "cluster\t%s\n", m.ClusterID)
	_, _ = fmt.Fprintf(table, "cluster version\t%d\n", m.ClusterVersion)
	_, _ = fmt.Fprintf(table, "written by\tcodeq %s\n", m.CreatedBy)
	_, _ = fmt.Fprintf(table, "shards\t%d\n", m.NumShards)
	_, _ = fmt.Fprintf(table, "state\t%s\n", byteSize(m.Bytes()))
	if err := table.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "The backup is whole. It holds payloads, results and webhook URLs, and it is not encrypted: protect it like the data directory.")
	return err
}

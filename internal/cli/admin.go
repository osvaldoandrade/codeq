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
	"golang.org/x/term"

	"github.com/osvaldoandrade/codeq/internal/archive"
)

// adminCmd has the commands that concern a whole installation.
func adminCmd(baseURL, producerToken, workerToken *string, admin *bool, security *tlsSettings) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "Backup of an installation",
	}
	cmd.AddCommand(adminBackupCmd(func() (*backupSource, error) {
		token := producerAuthToken(*producerToken, *workerToken)
		if token == "" {
			return nil, errors.New("token is required (run `codeq auth login` or set token)")
		}
		c, err := newClient(*baseURL, *producerToken, *workerToken, *admin, security)
		if err != nil {
			return nil, err
		}
		return &backupSource{client: c, token: token, begin: backupBegins, idle: backupPauses}, nil
	}))
	return cmd
}

// standardOutput stands for the standard output where a file is named.
const standardOutput = "-"

func adminBackupCmd(connect func() (*backupSource, error)) *cobra.Command {
	var (
		output, verify string
		force          bool
	)
	cmd := &cobra.Command{
		Use:   "backup",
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
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if verify != "" {
				return checkBackup(ctx, cmd.OutOrStdout(), verify)
			}
			source, err := connect()
			if err != nil {
				return err
			}
			if output == standardOutput {
				return passBackupOn(ctx, source, cmd.OutOrStdout(), cmd.ErrOrStderr())
			}
			m, err := saveBackup(ctx, source, output, force)
			if err != nil {
				return err
			}
			return describeBackup(cmd.OutOrStdout(), output, m)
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

// passBackupOn writes the backup to out while it arrives, and checks it on the
// way. Whoever reads out has all of it before the check ends, so the exit status
// of the command belongs to the backup.
func passBackupOn(ctx context.Context, source *backupSource, out, messages io.Writer) error {
	if file, ok := out.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		return errors.New("a backup is nothing for a terminal: name a file, or send the output to a program")
	}
	backup, err := source.open(ctx)
	if err != nil {
		return err
	}
	passed := io.TeeReader(backup, out)
	m, err := archive.Verify(ctx, passed)
	if err == nil {
		// The backup is complete, and the connection ends as it should.
		_, err = io.Copy(io.Discard, passed)
	}
	if err := errors.Join(err, backup.Close()); err != nil {
		if backup.failure != nil {
			return backup.failure
		}
		return err
	}
	return describeBackup(messages, "standard output", m)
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

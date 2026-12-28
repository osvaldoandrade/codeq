package server

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/memlimit"
	"github.com/osvaldoandrade/codeq/internal/restore"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

// restoreName is the word on the command line that asks for a restore.
const restoreName = "restore"

const restoreUsage = `Usage: %s restore --from <file> --data-dir <directory>

Writes the data directory of one node from a backup (codeq admin backup), and
checks the backup before. It needs no configuration and no running server.

  --from       the backup
  --data-dir   the directory to write, path in persistenceConfig of the node; it
               has to be empty or missing, unless this command was interrupted
               before and left it incomplete

The node that starts with the directory is a new cluster with the state of the
backup. Restore on one node only, also for a cluster: the others are added to it
with empty directories. See docs/recovery.md.
`

// restoreCommand runs the command restore with args and returns the exit status.
func restoreCommand(ctx context.Context, program string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(program+" "+restoreName, flag.ContinueOnError)
	from := flags.String("from", "", "")
	dataDir := flags.String("data-dir", "", "")
	if status, ok := parse(flags, args, restoreUsage, stderr); !ok {
		return status
	}
	if *from == "" || *dataDir == "" {
		return misused(flags, "restore needs --from and --data-dir")
	}
	mem, err := memlimit.ConfigureProcess(0, 0, memlimit.Source{}, nil)
	if err != nil {
		fmt.Fprintln(stderr, "[WARN] memory limit detection:", err)
	}
	sizes := memlimit.Derive(mem.LimitBytes, 1, memlimit.Overrides{})
	done, err := restore.Run(ctx, restore.Options{
		From: *from, DataDir: *dataDir,
		Build: buildinfo.Get().Version, Versions: clusterversion.Build(),
		Sizes:    pebblestore.Options{CacheBytes: sizes.CacheBytesPerShard, MemTableBytes: sizes.MemTableBytesPerShard},
		Progress: func(step string) { fmt.Fprintln(stdout, step) },
	})
	if err == nil {
		describeRestore(stdout, *dataDir, done)
	}
	return outcome(err, stderr)
}

// describeRestore says what was restored and what to do with it.
func describeRestore(out io.Writer, dataDir string, done restore.Result) {
	fmt.Fprintf(out, `restored the backup of %s into %s
  cluster           %s, a new one; the backup is of cluster %s
  cluster version   %d
  shards            %d, and persistenceConfig.numShards has to say the same
Start one node with this directory. To form a cluster, set raft.bootstrap to true
on this node and on no other. Start the others with empty directories and raft.join,
and add them with codeq cluster add.
`, done.Backup.CapturedAt().Format(time.RFC3339), dataDir, done.ClusterID, done.Backup.ClusterID, done.Backup.ClusterVersion, done.Backup.NumShards)
}

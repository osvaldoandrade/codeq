//go:build chaos && upgrade && unix

package chaos

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// The upgrade scenarios run two builds in one cluster (ADR 0024): the server
// under test and the one of the previous release.
var (
	flagPrevious       = flag.String("chaos.previous", "", "release to upgrade from, such as v0.6.0 (default: the newest one before HEAD)")
	flagPreviousServer = flag.String("chaos.previous.server", "", "server binary of that release, to use instead of building it from its tag")
)

const (
	// phaseTime is how long the workload runs against each state of the
	// cluster, and phaseDeliveries how many tasks workers have to receive in
	// it, within phaseTimeout, before the scenario goes on.
	phaseTime       = 4 * time.Second
	phaseDeliveries = 25
	phaseTimeout    = time.Minute
	// raiseTimeout bounds the time from the last step to a new cluster
	// version on every node.
	raiseTimeout = 60 * time.Second

	// envPin is raft.maxClusterVersion, and the catalog settings are what a
	// cluster of a release before v0.7.0 needs to have topics and schedules.
	envPin             = "RAFT_MAX_CLUSTER_VERSION="
	envTopicCatalog    = "RAFT_TOPIC_CATALOG_PROTOCOL="
	envScheduleCatalog = "RAFT_SCHEDULE_CATALOG_PROTOCOL="

	// A node logs the first line when it marks a directory that carries no
	// marker, and the second when a release that does not keep the marker has
	// run on the directory since.
	adoptedLine  = "data directory adopted"
	returnedLine = "data directory marked again"

	// versionBefore070 is the cluster version of the releases that do not
	// report one: they can apply the two catalogs.
	versionBefore070 clusterversion.Version = 1
)

// previous is the release the scenarios upgrade from.
var previous struct {
	once    sync.Once
	version string
	binary  string
	err     error
}

// previousRelease returns the version and the server binary of the previous
// release. It builds the binary on first use, from an export of the release's
// tag in a directory of its own, so nothing of this tree gets into it.
func previousRelease(t *testing.T) (version, binary string) {
	t.Helper()
	previous.once.Do(func() {
		if previous.version = *flagPrevious; previous.version == "" {
			previous.version, previous.err = releaseBefore(".")
		}
		switch {
		case previous.err != nil:
			previous.err = fmt.Errorf("there is no release tag before HEAD; fetch the tags with git fetch --tags: %w", previous.err)
		case *flagPreviousServer != "":
			previous.binary, previous.err = filepath.Abs(*flagPreviousServer)
		case work.err != nil:
			previous.err = work.err
		default:
			started := time.Now()
			previous.binary, previous.err = buildRelease(previous.version, filepath.Join(work.binDir, "previous"))
			t.Logf("built the server of %s in %s", previous.version, time.Since(started).Round(time.Millisecond))
		}
	})
	if previous.err != nil {
		t.Fatalf("previous release: %v", previous.err)
	}
	if filepath.Base(previous.binary) != serverName {
		t.Fatalf("the binary of the previous release must be called %s, or the watchdog cannot end it: %s", serverName, previous.binary)
	}
	return previous.version, previous.binary
}

// releaseBefore returns the tag of the newest release before the commit that is
// checked out in the repository at dir.
func releaseBefore(dir string) (string, error) {
	own, err := output("git", "-C", dir, "tag", "--points-at", "HEAD")
	if err != nil {
		return "", err
	}
	// A release candidate, v1.2.3-rc.1, is not a release.
	args := []string{"-C", dir, "describe", "--tags", "--abbrev=0", "--match", "v*", "--exclude", "v*-*"}
	for _, tag := range strings.Fields(own) {
		args = append(args, "--exclude", tag)
	}
	return output("git", args...)
}

// TestUpgrade_StartsFromTheReleaseBefore goes through the commits of two
// releases. CI also runs on the commit of a release that has its tag already,
// and an upgrade of a release from itself would test nothing.
func TestUpgrade_StartsFromTheReleaseBefore(t *testing.T) {
	// The settings of this machine stay out of it.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := output("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet")
	for _, commit := range []struct {
		tags []string
		want string
	}{
		{tags: []string{"v0.1.0"}, want: ""},
		{want: "v0.1.0"},
		{tags: []string{"v0.2.0-rc.1"}, want: "v0.1.0"},
		{tags: []string{"v0.2.0-rc.2", "v0.2.0"}, want: "v0.1.0"},
		{want: "v0.2.0"},
	} {
		git("commit", "--quiet", "--allow-empty", "--message", "a change")
		for _, tag := range commit.tags {
			git("tag", tag)
		}
		got, err := releaseBefore(dir)
		if got != commit.want || (err == nil) != (commit.want != "") {
			t.Errorf("on the commit with the tags %q: %q, %v; want %q", commit.tags, got, err, commit.want)
		}
	}
}

// buildRelease builds the server of a release into dir.
func buildRelease(version, dir string) (string, error) {
	root, err := output("git", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	source := filepath.Join(dir, "source")
	if err := os.MkdirAll(source, 0o755); err != nil {
		return "", err
	}
	archive := filepath.Join(dir, "source.tar")
	if _, err := output("git", "-C", root, "archive", "--output", archive, version); err != nil {
		return "", err
	}
	if _, err := output("tar", "-x", "-f", archive, "-C", source); err != nil {
		return "", err
	}
	binary := filepath.Join(dir, serverName)
	_, err = output("go", "build", "-C", source, "-o", binary, "./cmd/server")
	return binary, err
}

// output runs a command and returns what it printed.
func output(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		var failed *exec.ExitError
		if errors.As(err, &failed) {
			err = fmt.Errorf("%w: %s", err, failed.Stderr)
		}
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// upgrade is a scenario that moves nodes between two builds.
type upgrade struct {
	*scenario
	previous string
	current  string
	// start is the cluster version of three nodes of the previous release,
	// and goBack the highest one at which a node may go back to it.
	start  clusterversion.Version
	goBack clusterversion.Version
	// reports says that the previous release knows the cluster version, and
	// with it the marker of the data directory.
	reports bool
}

// runUpgrade runs steps against a cluster that starts on the previous
// release, with the given schedules.
func runUpgrade(t *testing.T, schedules, env []string, steps func(u *upgrade)) {
	t.Helper()
	version, binary := previousRelease(t)
	current := serverBinary(t)
	t.Logf("from %s to this build, which supports cluster versions %d to %d",
		version, clusterversion.Build().Min, clusterversion.Build().Max)
	runPlan(t, plan{
		cluster: clusterSpec{binary: binary, env: env}, schedules: schedules, tags: "chaos,upgrade",
		nemesis: func(s *scenario) {
			u := &upgrade{scenario: s, previous: binary, current: current, goBack: versionBefore070}
			report, err := u.version(s.cluster.ids[0])
			if err != nil {
				u.problem("%v", err)
				return
			}
			if u.reports = report.Max > 0; u.reports {
				// Such a cluster has raised its version by itself, or will.
				u.start, u.goBack = report.Max, report.Max
				u.awaitVersion(report.Max)
			}
			// A previous release that orders a queue has the ordered queue from the
			// start, so that the old and the new nodes work on it together.
			if u.start >= clusterversion.ConcurrencyKeys.Since() && !u.createOrdered() {
				return
			}
			if u.phase("three nodes of the previous release") {
				steps(u)
			}
		},
	})
}

// ok reports whether the scenario should go on.
func (u *upgrade) ok() bool { return len(u.problems) == 0 && !u.stalled }

// running returns the nodes that run the given binary.
func (u *upgrade) running(binary string) []string {
	var out []string
	for _, id := range u.cluster.ids {
		if u.cluster.nodes[id].binary == binary {
			out = append(out, id)
		}
	}
	return out
}

func (u *upgrade) runs(id, binary string) bool { return u.cluster.nodes[id].binary == binary }

// replace moves one node to another binary on its data directory, as a
// rolling upgrade or a rollback does, and waits for the next acknowledged
// write.
func (u *upgrade) replace(id, binary string, env ...string) bool {
	name := "upgrade"
	if binary == u.previous {
		name = "roll back"
	}
	return u.ok() && u.inject(name, id, true, func() error { return u.cluster.Replace(id, binary, env...) }) && u.settle(name+" "+id)
}

// replaceAll is replace for every node that does not run the binary yet, one
// after the other.
func (u *upgrade) replaceAll(binary string, env ...string) bool {
	for _, id := range u.cluster.ids {
		if !u.runs(id, binary) && !u.replace(id, binary, env...) {
			return false
		}
	}
	return true
}

// leadFrom makes a node of the given build lead. It stops the leader, waits
// until the others have elected one of themselves, and starts it again, until
// an election gives such a node. A leader that is only restarted is back before
// the others miss it, and stands again.
func (u *upgrade) leadFrom(binary string) bool {
	// Of the two that are left, the one that stands second wins: when the first
	// asks, the other still counts on the old leader. Mostly that is the one
	// that was started last, so a node that was never restarted wins only about
	// one election in three.
	const tries = 40
	for range tries {
		leader := u.leader()
		if leader == "" {
			return false
		}
		if u.runs(leader, binary) {
			u.t.Logf("%s leads", leader)
			return true
		}
		if !u.inject("stop", leader, true, func() error { return u.cluster.Stop(leader) }) || !u.settle("stop "+leader) ||
			!u.inject("restart", leader, true, func() error { return u.cluster.Restart(leader) }) || !u.settle("restart "+leader) {
			return false
		}
	}
	u.problem("no node of the wanted build led after %d elections", tries)
	return false
}

// with calls do, which starts a node that is down, while the node has another binary.
func (c *Cluster) with(id, binary string, do func() error) error {
	n := c.nodes[id]
	own := n.binary
	n.binary = binary
	defer func() { n.binary = own }()
	return do()
}

// refuses requires that a node that is down does not start with another binary on its
// data directory, for the reason given.
func (c *Cluster) refuses(id, binary, reason string) error {
	n := c.nodes[id]
	n.mark("start with %s, which has to refuse the data directory", binary)
	if err := c.with(id, binary, n.start); err != nil {
		return err
	}
	n.mu.Lock()
	exited := n.exited
	n.mu.Unlock()
	select {
	case <-exited:
	case <-time.After(startTimeout):
		return fmt.Errorf("%s runs with the binary that has to refuse its data directory", id)
	}
	return c.endedBecause(id, reason)
}

// endedBecause requires that a node which has ended on its own gave the reason. It is no
// crash then.
func (c *Cluster) endedBecause(id, reason string) error {
	n := c.nodes[id]
	n.mu.Lock()
	n.crash = nil
	n.mu.Unlock()
	if said := c.LogTail(id, 20); !strings.Contains(said, reason) {
		return fmt.Errorf("%s ends for another reason than %q\n%s", id, reason, said)
	}
	return nil
}

// phase runs the workload against the cluster as it is, until some time has
// passed and workers have received a number of tasks. That tasks keep being
// delivered in every state of an upgrade is half of what the scenarios are
// for.
func (u *upgrade) phase(what string) bool {
	if !u.ok() {
		return false
	}
	started := time.Now()
	for {
		created, delivered := u.acknowledgedSince(started)
		took := time.Since(started)
		if took >= phaseTime && delivered >= phaseDeliveries {
			u.t.Logf("%s: %d creates acknowledged and %d tasks delivered in %s", what, created, delivered, took.Round(time.Millisecond))
			return true
		}
		if took >= phaseTimeout {
			u.problem("%s: only %d creates acknowledged and %d tasks delivered in %s", what, created, delivered, took.Round(time.Millisecond))
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// acknowledgedSince counts the creates and the deliveries that began after t.
func (u *upgrade) acknowledgedSince(t time.Time) (created, delivered int) {
	for _, op := range u.history.Ops() {
		if op.Outcome != Ack || op.Task == nil || op.Start.Before(t) {
			continue
		}
		if op.Kind == KindCreate {
			created++
		}
		if op.Kind == KindClaim {
			delivered++
		}
	}
	return created, delivered
}

// mixed runs the workload with two builds in the cluster, first under a
// leader of the previous release and then under one of this build: each has to
// work as the follower of the other.
func (u *upgrade) mixed(what string) bool {
	return u.leadFrom(u.previous) && u.phase(what+", the previous release leading") &&
		u.leadFrom(u.current) && u.phase(what+", this build leading")
}

// version returns what a node says about the cluster version. A release that
// does not know it answers with its build only: the zero report.
func (u *upgrade) version(id string) (clusterversion.Report, error) {
	var report clusterversion.Report
	status, body, err := u.cluster.get(id, "/version", "", requestTimeout)
	if err != nil {
		return report, fmt.Errorf("GET /version on %s: %w", id, err)
	}
	if status != http.StatusOK {
		return report, fmt.Errorf("GET /version on %s: status %d", id, status)
	}
	return report, json.Unmarshal(body, &report)
}

// requireVersion records a problem for every node of this build that is not
// at the given cluster version.
func (u *upgrade) requireVersion(want clusterversion.Version) {
	for _, id := range u.running(u.current) {
		if report, err := u.version(id); err != nil || report.Current != want {
			u.problem("%s is at cluster version %d (%v), want %d", id, report.Current, err, want)
		}
	}
}

// awaitVersion waits until every node is at the given cluster version and,
// above version 0, names the same cluster.
func (u *upgrade) awaitVersion(want clusterversion.Version) bool {
	return u.awaitVersionOn(u.cluster.ids, want)
}

// awaitVersionOn is awaitVersion for some of the nodes.
func (u *upgrade) awaitVersionOn(ids []string, want clusterversion.Version) bool {
	started := time.Now()
	last := map[string]clusterversion.Report{}
	for time.Since(started) < raiseTimeout {
		clusters := map[string]bool{}
		there := 0
		for _, id := range ids {
			report, err := u.version(id)
			if err != nil {
				continue
			}
			last[id] = report
			clusters[report.ClusterID] = true
			if report.Current == want && (want == 0) == (report.ClusterID == "") {
				there++
			}
		}
		if there == len(ids) && len(clusters) == 1 {
			u.t.Logf("cluster version %d on %s %s after the last step", want, strings.Join(ids, ", "), time.Since(started).Round(time.Millisecond))
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	u.problem("the nodes did not reach cluster version %d within %s: %+v", want, raiseTimeout, last)
	return false
}

// putTopic writes an entry of the topic catalog through a node.
func (u *upgrade) putTopic(id string) int {
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 5, "deadLetterTopicRef": "upgrade-dlq"}
	return u.api.send(id, http.MethodPut, "/v1/codeq/admin/topics/upgrade", producerToken, policy, requestTimeout).status
}

// putSchedule writes an entry of the schedule catalog through a node. It is
// paused: the schedule of the workload is another one.
func (u *upgrade) putSchedule(id string) int {
	spec := map[string]any{"cron": "@hourly", "command": commandTick, "paused": true}
	return u.api.send(id, http.MethodPut, "/v1/codeq/admin/schedules/upgrade-paused", producerToken, spec, requestTimeout).status
}

// requireCatalogs records a problem for every node of this build whose
// catalogs do not answer as they should: 503 until the version that opens
// them, and with a success from then on.
func (u *upgrade) requireCatalogs(open bool) {
	for _, id := range u.running(u.current) {
		topic, schedule := u.putTopic(id), u.putSchedule(id)
		closed := topic == http.StatusServiceUnavailable && schedule == http.StatusServiceUnavailable
		works := topic/100 == 2 && schedule/100 == 2
		if (open && !works) || (!open && !closed) {
			u.problem("the catalogs of %s answered %d and %d; open: %t", id, topic, schedule, open)
		}
	}
}

// requireTrail records a problem for every node of this build whose audit trail
// is not as it should be: empty until the version that opens it, although topics
// and schedules were written, and with a record of such a write from then on.
func (u *upgrade) requireTrail(open bool) {
	for _, id := range u.running(u.current) {
		started := time.Now()
		for {
			records, err := u.trail(id)
			if err == nil && records > 0 == open {
				break
			}
			// A follower can be behind the leader. A record that is there
			// too early does not go away.
			if err == nil && !open || time.Since(started) > raiseTimeout {
				u.problem("the audit trail of %s has %d records (%v); open: %t", id, records, err, open)
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// trail counts the records on the first page of the audit trail of a node.
func (u *upgrade) trail(id string) (int, error) {
	status, body, err := u.cluster.get(id, "/v1/codeq/admin/audit", producerToken, requestTimeout)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return 0, fmt.Errorf("status %d: %s", status, body)
	}
	var page struct {
		Records []json.RawMessage `json:"records"`
	}
	err = json.Unmarshal(body, &page)
	return len(page.Records), err
}

// createTheRest creates the schedules and the ordered queue the cluster does not
// have yet. The schedule of commandCatchUp and the queue need cluster version 2.
func (u *upgrade) createTheRest() bool {
	for _, command := range scheduleCommands {
		if slices.Contains(u.schedules, command) {
			continue
		}
		if err := u.createSchedule(command); err != nil {
			u.problem("%v", err)
			return false
		}
	}
	return u.ordered || u.createOrdered()
}

// createOrdered creates the ordered queue.
func (u *upgrade) createOrdered() bool {
	if !u.ok() {
		return false
	}
	if err := u.orderQueue(); err != nil {
		u.problem("%v", err)
		return false
	}
	return true
}

// requireLogged requires that each node has logged a line the given number of
// times since the scenario began.
func (u *upgrade) requireLogged(line string, times int) {
	if u.reports {
		times = 0 // the previous release keeps the marker too
	}
	for _, id := range u.cluster.ids {
		log, err := os.ReadFile(filepath.Join(u.cluster.nodes[id].dir, "node.log"))
		if err != nil {
			u.problem("read the log of %s: %v", id, err)
			continue
		}
		if n := strings.Count(string(log), line); n != times {
			u.problem("%s logged %q %d times, want %d", id, line, n, times)
		}
	}
}

// A rolling upgrade, one node at a time, on a cluster that never enabled the
// catalogs: one new node with two old, two new with one old, three new. The
// cluster version stays where it is, and what it holds back stays closed,
// until the last node arrives. Then the version rises by itself.
func TestUpgrade_NodeByNodeThenTheRaise(t *testing.T) {
	runUpgrade(t, nil, []string{envTopicCatalog, envScheduleCatalog}, func(u *upgrade) {
		open := u.start >= clusterversion.TopicCatalog.Since()
		for i, id := range u.cluster.ids {
			if !u.replace(id, u.current) {
				return
			}
			if i == len(u.cluster.ids)-1 {
				break
			}
			if !u.mixed(fmt.Sprintf("%d new and %d old", i+1, len(u.cluster.ids)-i-1)) {
				return
			}
			u.requireVersion(u.start)
			u.requireCatalogs(open)
			u.requireTrail(u.start >= clusterversion.AuditTrail.Since())
		}
		if !u.ok() || !u.awaitVersion(clusterversion.Build().Max) {
			return
		}
		u.requireCatalogs(true)
		if u.createTheRest() {
			u.requireTrail(true)
			u.phase("three new nodes after the raise")
		}
	})
}

// Every node goes to this build and back to the previous release, on the
// directories this build has marked, while the pin holds the cluster at a
// version the previous release can apply: at the one it started from, and at
// the highest one. Then the cluster is upgraded for good. It has a schedule
// all the time, enabled the way a release before v0.7.0 needs it.
func TestUpgrade_RollBackBeforeTheRaise(t *testing.T) {
	runUpgrade(t, []string{commandTick}, nil, func(u *upgrade) {
		held := []clusterversion.Version{u.start}
		if u.goBack > u.start {
			held = append(held, u.goBack)
		}
		for returns, version := range held {
			if !u.replaceAll(u.current, envPin+strconv.Itoa(int(version))) || !u.awaitVersion(version) ||
				!u.phase(fmt.Sprintf("three new nodes, held at cluster version %d", version)) {
				return
			}
			u.requireVersion(version)
			u.requireLogged(adoptedLine, 1)
			u.requireLogged(returnedLine, returns)
			first := u.cluster.ids[0]
			if !u.replace(first, u.previous) || !u.phase("rolling back: two new nodes and one old") || !u.replaceAll(u.previous) ||
				!u.phase(fmt.Sprintf("three nodes back on the previous release, at cluster version %d", version)) {
				return
			}
		}
		if !u.replaceAll(u.current, envPin) || !u.awaitVersion(clusterversion.Build().Max) || !u.createTheRest() ||
			!u.phase("three new nodes after the raise") {
			return
		}
		u.requireCatalogs(true)
		u.requireLogged(adoptedLine, 1)
		u.requireLogged(returnedLine, len(held))
	})
}

// The way back from a raise (docs/upgrading.md): a backup from before it. The cluster
// is held at the highest version that the previous release can apply when the backup is
// taken, and raised after it. Then it is gone. The backup is restored with this build and
// with the same pin, and the node goes back to the previous release, which goes on with
// a log that begins at the time of the restore. Later it is upgraded again.
func TestUpgrade_BackFromTheRaiseWithABackup(t *testing.T) {
	runUpgrade(t, []string{commandTick}, nil, func(u *upgrade) {
		pin := envPin + strconv.Itoa(int(u.goBack))
		if !u.addBallast() || !u.replaceAll(u.current, pin) || !u.awaitVersion(u.goBack) {
			return
		}
		// The backup has the rest of the workload too, if the previous release can.
		if u.goBack >= clusterversion.ConcurrencyKeys.Since() && !u.createTheRest() {
			return
		}
		if !u.phase(fmt.Sprintf("three new nodes, held at cluster version %d", u.goBack)) {
			return
		}
		// Below version 3 the others do not pass the request on to the leader.
		taken := u.requestBackup(u.cluster.ids, filepath.Join(u.dir, "before-the-raise.tar"), false, leaderTimeout)()
		if taken == nil {
			u.problem("no node has sent a whole backup within %s", leaderTimeout)
			return
		}
		for _, id := range u.cluster.ids {
			if !u.replace(id, u.current, envPin) {
				return
			}
		}
		if !u.awaitVersion(clusterversion.Build().Max) || !u.phase("three new nodes after the raise") {
			return
		}
		node := u.loseAndRestore(taken, pin)
		if node == "" || !u.awaitVersion(u.goBack) || !u.replace(node, u.previous) ||
			!u.phase("one node of the previous release, from the backup") || !u.killAndRestart(node) || !u.phase("the same after a restart") {
			return
		}
		if u.replace(node, u.current, envPin) && u.awaitVersion(clusterversion.Build().Max) && (u.ordered || u.createTheRest()) {
			u.phase("the same node after another upgrade")
		}
	})
}

// waitsEmpty reports whether a release knows the directory of a node that has begun empty
// and is no member yet (datadir.Joining), and waits on it as this build does. A release
// before v0.8.0 would take part at once, so it has to refuse the directory.
func waitsEmpty(version string) bool {
	var minor int
	n, _ := fmt.Sscanf(version, "v0.%d.", &minor)
	return n == 0 || minor >= 8
}

// waitsOrCannotJoin starts a release that waitsEmpty knows on the directory of a node
// that is down. start returns once the node waits. The release may also end, when the
// cluster is at the newest version of this build and it does not support that one.
func (c *Cluster) waitsOrCannotJoin(id, binary string, start func() error) error {
	err := c.with(id, binary, start)
	if errors.Is(err, errExited) {
		return c.endedBecause(id, fmt.Sprintf("the cluster is at version %d and this build supports", clusterversion.Build().Max))
	}
	return errors.Join(err, c.Kill(id))
}

// goBackEmpty starts a node that waits to be added with the previous release on its
// directory, and then with its own binary again.
func (u *upgrade) goBackEmpty(id string) error {
	if err := u.cluster.Kill(id); err != nil {
		return err
	}
	outside := func() error { return u.cluster.StartOutside(id) }
	if !waitsEmpty(previous.version) {
		return errors.Join(u.cluster.refuses(id, u.previous, "has data format 2"), outside())
	}
	return errors.Join(u.cluster.waitsOrCannotJoin(id, u.previous, outside), outside())
}

// A node loses its disk while the upgrade is half done. With this build it waits to be
// added, and the commands for that need cluster version 3. The version rises although
// the node waits. With the previous release it must not take part at once either.
func TestUpgrade_LoseDisk(t *testing.T) {
	runUpgrade(t, []string{commandTick}, nil, func(u *upgrade) {
		if u.start == 0 {
			t.Logf("nobody can tell whether a cluster at version 0 was there before")
			return
		}
		first, lost, last := u.cluster.ids[0], u.cluster.ids[1], u.cluster.ids[2]
		if !u.replace(first, u.current) || !u.inject("kill", lost, true, func() error { return u.cluster.Kill(lost) }) {
			return
		}
		u.cluster.nodes[lost].binary = u.current
		if !u.inject("start-empty", lost, true, func() error { return u.cluster.StartEmpty(lost) }) || !u.settle("start-empty "+lost) ||
			!u.replace(last, u.current) || !u.awaitVersionOn([]string{first, last}, clusterversion.Build().Max) {
			return
		}
		if !u.inject("go back", lost, true, func() error { return u.goBackEmpty(lost) }) || !u.settle("go back "+lost) {
			return
		}
		if u.giveBack(lost) && u.awaitVersion(clusterversion.Build().Max) && u.createTheRest() {
			u.phase("three new nodes, one of them with a new disk")
		}
	})
}

// A node that has begun empty goes back to the previous release: one that waits to be
// added, and one that still asks. The previous release has to do the same on that
// directory, or to refuse it, or to say that it does not support the version of the
// cluster. Only the first store says what the node is (datadir.Joining), and a release
// opens one store after the other. So one that refuses the directory has to do it at the
// first store, before it changes any of the others. This build goes on with the directory
// afterwards.
func TestUpgrade_GoBackWithoutData(t *testing.T) {
	version, previous := previousRelease(t)
	var minor int
	if n, _ := fmt.Sscanf(version, "v0.%d.", &minor); n == 1 && minor < 7 {
		t.Skipf("%s does not know that a directory can have a format, and starts on any", version)
	}
	const shards = 3
	c, err := startCluster(clusterSpec{binary: serverBinary(t), shards: shards}, scenarioDir(t, *flagSeed), newEnvironment(*flagRate), *flagLatency, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// An empty node takes a cluster at version 0 for one that was formed just now.
	if u := (&upgrade{scenario: &scenario{t: t, cluster: c}}); !u.awaitVersion(clusterversion.Build().Max) {
		t.FailNow()
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	one, two, lost := c.ids[0], c.ids[1], c.ids[2]
	data := c.nodes[lost].data()
	for _, tc := range []struct {
		stop   []string
		reason string
	}{
		{[]string{lost}, "waits to be added"},
		{[]string{lost, one, two}, "still without an answer: " + one + ", " + two},
	} {
		for _, id := range tc.stop {
			must(c.Kill(id))
		}
		must(errors.Join(os.RemoveAll(data), os.MkdirAll(data, 0o755)))
		must(c.nodes[lost].start())
		must(c.awaitReason(lost, tc.reason))
		must(c.Kill(lost))

		if waitsEmpty(version) {
			must(c.waitsOrCannotJoin(lost, previous, func() error {
				return errors.Join(c.nodes[lost].start(), c.awaitReason(lost, tc.reason))
			}))
		} else {
			before, err := otherStores(data, shards)
			must(err)
			must(c.refuses(lost, previous, datadir.ShardPath(data, shards, 0)+" has data format 2"))
			after, err := otherStores(data, shards)
			must(err)
			if len(before) == 0 || !maps.Equal(before, after) {
				t.Errorf("%s has changed a store after the first one of a node that %s: %d files before, %d after", version, tc.reason, len(before), len(after))
			}
		}
		must(c.nodes[lost].start())
		must(c.awaitReason(lost, tc.reason))
	}
}

// awaitReason waits until a node says on /readyz why it is no member.
func (c *Cluster) awaitReason(id, reason string) error {
	deadline := time.Now().Add(startTimeout)
	for {
		_, body, err := c.get(id, "/readyz", "", time.Second)
		if err == nil && strings.Contains(string(body), reason) {
			return nil
		}
		if err := c.nodes[id].crashed(); err != nil {
			return fmt.Errorf("%w\n%s", err, c.LogTail(id, 40))
		}
		if time.Now().After(deadline) {
			return errors.Join(err, fmt.Errorf("GET /readyz of %s does not say %q within %s: %s\n%s", id, reason, startTimeout, body, c.LogTail(id, 40)))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// otherStores returns every file of every store but the first, with what is in it.
func otherStores(data string, shards int) (map[string]string, error) {
	files := map[string]string{}
	for i := 1; i < shards; i++ {
		if err := filepath.WalkDir(datadir.ShardPath(data, shards, i), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			content, err := os.ReadFile(path)
			files[path] = string(content)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return files, nil
}

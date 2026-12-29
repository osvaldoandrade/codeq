package clusterversion

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// closedVersion is a cluster version that a release has shipped, with every
// feature in it.
type closedVersion struct {
	version  Version
	release  string
	features []string
}

// closed lists the cluster versions that no longer change, oldest first: the
// features of a version are fixed once a release has shipped it, because
// clusters are at that version then, with members that know those features and
// no others. New features take the version after the last one here.
//
// Cutting a minor release closes its version: add a line with the features it
// has (CONTRIBUTING.md, "Cutting a release"). A minor release that introduced
// none repeats the line before it under its own number. From 1.0.0 on the same
// holds for each release candidate of a minor release.
var closed = []closedVersion{
	{version: 1, release: "0.6.0", features: []string{"schedule-catalog", "topic-catalog"}},
	{version: 2, release: "0.7.0", features: []string{"cancellation", "concurrency-keys", "dispatch-limits", "finished-index", "queue-policy", "queue-state", "schedules-v2"}},
	{version: 3, release: "0.8.0", features: []string{"audit-trail", "cluster-backup", "cluster-members", "schedule-reasons", "worker-names"}},
	{version: 4, release: "0.9.0", features: []string{"callback-outbox", "topic-subscriptions", "worker-subscription-sweep"}},
	{version: 4, release: "1.0.0-rc.1", features: []string{"callback-outbox", "topic-subscriptions", "worker-subscription-sweep"}},
}

// open is the version that new features take.
func open() Version { return closed[len(closed)-1].version + 1 }

// The rules of the list of features. A new line that breaks one fails here
// and not in a cluster.
func TestFeaturesFollowTheRulesOfTheList(t *testing.T) {
	name := regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	names := map[string]bool{}
	previous := Min + 1
	for _, f := range Features() {
		if !name.MatchString(f.Name()) || names[f.Name()] {
			t.Errorf("feature %q: the name is not unique or not lowercase words joined by dashes", f.Name())
		}
		names[f.Name()] = true
		if strings.TrimSpace(f.Below()) == "" {
			t.Errorf("feature %s does not say what it does below cluster version %d", f, f.Since())
		}
		if f.Since() < previous {
			t.Errorf("feature %s of cluster version %d comes after one of version %d; keep the list in order", f, f.Since(), previous)
		}
		if f.Since() > open() {
			t.Errorf("feature %s takes cluster version %d; the open one is %d, and all features of a release share it", f, f.Since(), open())
		}
		previous = f.Since()
	}
	if got := Build(); got.Min != Min || got.Max != previous {
		t.Errorf("Build() = %+v, want %d to %d, the version of the last feature", got, Min, previous)
	}
}

// A released version keeps exactly the features it was released with.
func TestAReleasedClusterVersionDoesNotChange(t *testing.T) {
	for _, c := range closed {
		if c.version <= Min {
			continue // always on; its features are no longer listed
		}
		var got []string
		for _, f := range Features() {
			if f.Since() == c.version {
				got = append(got, f.Name())
			}
		}
		for _, name := range got {
			if !slices.Contains(c.features, name) {
				t.Errorf("feature %s is in cluster version %d, which v%s has shipped: clusters are at that version with members that do not know the feature. Give it version %d",
					name, c.version, c.release, open())
			}
		}
		for _, name := range c.features {
			if !slices.Contains(got, name) {
				t.Errorf("feature %s of cluster version %d, shipped in v%s, was renamed, moved or removed", name, c.version, c.release)
			}
		}
	}
}

// closing returns the releases of a changelog that close a cluster version: each
// minor release since there are cluster versions and, from 1.0.0 on, each of its
// candidates. A cluster runs on such a candidate and goes on to the next one node
// by node. Before 1.0.0 a candidate is a preview, and nothing is upgraded from it.
func closing(changelog string) []string {
	var releases []string
	for _, heading := range regexp.MustCompile(`(?m)^## \[((\d+)\.(\d+)\.0(-rc\.\d+)?)\]`).FindAllStringSubmatch(changelog, -1) {
		major, _ := strconv.Atoi(heading[2])
		minor, _ := strconv.Atoi(heading[3])
		candidate := heading[4] != ""
		if major > 0 || minor >= 7 && !candidate {
			releases = append(releases, heading[1])
		}
	}
	return releases
}

func TestWhichReleasesCloseAClusterVersion(t *testing.T) {
	var changelog strings.Builder
	for _, release := range []string{
		"2.0.0-rc.1", "1.1.0-rc.10", "1.0.1", "1.0.1-rc.1", "1.0.0", "1.0.0-rc.2", "0.10.0", "0.8.0-rc.2", "0.7.1", "0.7.0", "0.6.0",
	} {
		fmt.Fprintf(&changelog, "\n## [%s] - 2027-06-01\n\n### Fixed\n\n- Something of 1.2.0.\n", release)
	}
	want := []string{"2.0.0-rc.1", "1.1.0-rc.10", "1.0.0", "1.0.0-rc.2", "0.10.0", "0.7.0"}
	if got := closing(changelog.String()); !slices.Equal(got, want) {
		t.Errorf("closing = %q, want %q", got, want)
	}
}

// Forgetting to close a version would let the next release add features to
// it. A release that is cut has its section in the changelog, so this fails
// in the pull request that cuts it.
func TestEveryMinorReleaseHasClosedItsClusterVersion(t *testing.T) {
	changelog, err := os.ReadFile("../../../CHANGELOG.md")
	if err != nil {
		t.Fatalf("read the changelog: %v", err)
	}
	for _, release := range closing(string(changelog)) {
		if !slices.ContainsFunc(closed, func(c closedVersion) bool { return c.release == release }) {
			t.Errorf("v%s is released and its cluster version is still open: add version %d with its features to the list of closed versions in this file", release, open())
		}
	}
}

// Operators look a feature up in the guide when a request answers 503 or a
// log line says that the cluster version rose.
func TestTheOperatorGuideListsEveryFeature(t *testing.T) {
	guide, err := os.ReadFile("../../../docs/upgrading.md")
	if err != nil {
		t.Fatalf("read the guide: %v", err)
	}
	for _, f := range Features() {
		row := regexp.MustCompile(fmt.Sprintf("(?m)^\\| %d \\| `%s` \\| [^|]+ \\| %s \\|$", f.Since(), regexp.QuoteMeta(f.Name()), regexp.QuoteMeta(f.Below())))
		if !row.Match(guide) {
			t.Errorf("docs/upgrading.md has no row for feature %s of cluster version %d that says %q", f, f.Since(), f.Below())
		}
	}
}

func TestBetweenReturnsWhatARaiseTurnsOn(t *testing.T) {
	if got := Between(0, 1); len(got) != 2 || got[0] != TopicCatalog || got[1] != ScheduleCatalog {
		t.Errorf("Between(0, 1) = %v, want the two catalogs", got)
	}
	if got := Between(1, 1); got != nil {
		t.Errorf("Between(1, 1) = %v, want nothing", got)
	}
	if got := Between(Build().Max, Build().Max+1); got != nil {
		t.Errorf("features above the newest version: %v", got)
	}
	// The caller gets a copy: changing it does not change the list.
	all := Features()
	all[0] = Feature{}
	if Features()[0] != TopicCatalog {
		t.Error("Features returned the list itself")
	}
}

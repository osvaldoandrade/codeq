package clusterversion

import "fmt"

// Range is the cluster versions a build can run at.
type Range struct {
	Min Version
	Max Version
}

// Build returns the range of the running binary: from Min to the version of
// the newest feature it knows.
func Build() Range {
	newest := Min
	for _, f := range introduced {
		newest = max(newest, f.since)
	}
	return Range{Min: Min, Max: newest}
}

// Check returns an UnsupportedError when a build of this range cannot be a
// member of a cluster at v.
func (r Range) Check(v Version) error {
	if v < r.Min || v > r.Max {
		return &UnsupportedError{Cluster: v, Build: r}
	}
	return nil
}

// UnsupportedError reports a build that cannot run in its cluster. Either
// the cluster has moved past what the build knows, which is what rolling
// back after the version was raised looks like, or the upgrade skipped a
// release.
type UnsupportedError struct {
	// Cluster is the version of the cluster.
	Cluster Version
	// Build is the range of the running binary.
	Build Range
}

func (e *UnsupportedError) Error() string {
	if e.Cluster > e.Build.Max {
		return fmt.Sprintf("the cluster is at version %d and this build supports %d at most: run the release the cluster was upgraded to; "+
			"going back needs a restore from a backup taken before the version was raised (docs/upgrading.md)", e.Cluster, e.Build.Max)
	}
	return fmt.Sprintf("the cluster is at version %d and this build needs at least %d: an upgrade cannot skip a minor release; "+
		"install the release in between and wait until the cluster version rises (docs/upgrading.md)", e.Cluster, e.Build.Min)
}

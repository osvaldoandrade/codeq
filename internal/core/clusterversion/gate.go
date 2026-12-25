package clusterversion

import (
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Gate answers, on one node, which features its cluster may use. It starts at
// Min and only ever rises. It is safe for concurrent use.
type Gate struct {
	version atomic.Int64
	// early lists the features that are on whatever the version is. It is
	// fixed when the gate is built.
	early []Feature
}

// NewGate returns a gate at Min. The early features are on from the start,
// whatever the cluster version is. That is for a feature that had a switch of
// its own before the cluster version existed, on a node whose operator has
// turned that switch on.
func NewGate(early ...Feature) *Gate {
	g := &Gate{early: early}
	g.version.Store(int64(Min))
	return g
}

// Enabled reports whether the cluster may use the feature. It costs one
// atomic load and a comparison, so a hot path can ask on every call.
func (g *Gate) Enabled(f Feature) bool {
	return Version(g.version.Load()) >= f.since || g.enabledEarly(f)
}

func (g *Gate) enabledEarly(f Feature) bool {
	return len(g.early) > 0 && slices.Contains(g.early, f)
}

// Require returns a DisabledError when the cluster may not use the feature.
func (g *Gate) Require(f Feature) error {
	if g.Enabled(f) {
		return nil
	}
	return &DisabledError{Feature: f, Cluster: g.Version()}
}

// Version returns the cluster version as this node knows it.
func (g *Gate) Version() Version { return Version(g.version.Load()) }

// Raise moves the gate up to v and returns the version it was at before. A
// gate at v or above stays where it is: a node that replays its log sees old
// versions again.
func (g *Gate) Raise(v Version) (from Version) {
	for {
		current := g.version.Load()
		if int64(v) <= current || g.version.CompareAndSwap(current, int64(v)) {
			return Version(current)
		}
	}
}

// DisabledError reports a feature the cluster cannot use yet. A client gets
// 503 feature_unavailable: the request is valid, and the same request
// succeeds once the cluster version has risen.
type DisabledError struct {
	Feature Feature
	Cluster Version
}

func (e *DisabledError) Error() string {
	return fmt.Sprintf("%s needs cluster version %d and the cluster is at %d; it rises by itself once every node runs a build that supports it, "+
		"unless raft.maxClusterVersion holds it back (docs/upgrading.md)", e.Feature.name, e.Feature.since, e.Cluster)
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable.
func (e *DisabledError) Unwrap() error { return domain.ErrFeatureUnavailable.Withf("%s", e.Error()) }

package server

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// CheckConfig reports what NewApplication would refuse in cfg and
// cfg.Validate does not look at: an outbound policy that names a scheme or a
// host that cannot be, no auth provider for producers, one that does not exist
// or cannot be built from its configuration, a stream for workers without a
// provider for them, Raft timings that contradict each other, an address that
// Raft cannot announce or one that leaves a shard without a port. The error
// joins everything it finds.
//
// It opens no store and no socket, so a configuration can be checked away
// from the server that will run it. It does build the auth providers: none
// of those that ship with the server connects to anything before it has a
// token to check, but one that a program registers itself may.
func CheckConfig(cfg *config.Config, opts ...ApplicationOption) error {
	app, optionsErr := optionsOf(cfg, opts)
	_, policyErr := newWebhookPolicy(cfg)
	return errors.Join(optionsErr, policyErr, checkProducers(cfg, app), installValidators(app, cfg), checkWorkerStream(cfg, app), checkRaftConfig(cfg))
}

// optionsOf returns an application that has nothing but what the options set.
func optionsOf(cfg *config.Config, opts []ApplicationOption) (*Application, error) {
	app := &Application{Config: cfg}
	errs := make([]error, 0, len(opts))
	for _, opt := range opts {
		errs = append(errs, opt(app))
	}
	return app, errors.Join(errs...)
}

// errNoIdentity refuses a server that could check no token of a producer, and so
// could take no task. The last sentence is for whoever upgrades: up to v0.9.0 the
// same configuration started.
var errNoIdentity = &config.ValueError{
	Key: "identityServiceUrl",
	Problem: "is required, or identityJwksUrl with identityIssuer: they say who signs the tokens of producers. " +
		"To check the tokens in another way, name a provider in producerAuthProvider, such as static. " +
		"Up to v0.9.0 the default was http://api.codecompany.ai",
}

// checkProducers returns an error when nothing says how to check the tokens of
// producers: no setting, and no validator that a program has installed.
func checkProducers(cfg *config.Config, app *Application) error {
	if cfg.ProducerAuthProvider != "" || app.ProducerValidator != nil {
		return nil
	}
	return errNoIdentity
}

// checkWorkerStream looks for a provider by its name and not only for a validator:
// one that failed to build has its own error.
func checkWorkerStream(cfg *config.Config, app *Application) error {
	if strings.TrimSpace(cfg.WorkerStreamAddr) != "" && app.WorkerValidator == nil && cfg.WorkerAuthProvider == "" {
		return errNoWorkerValidator
	}
	return nil
}

func checkRaftConfig(cfg *config.Config) error {
	if !cfg.Raft.Enabled {
		return nil
	}
	settings := raftSettings(cfg)
	// A missing ID is an error of cfg.Validate and must not hide the timings.
	settings.SelfID = cmp.Or(settings.SelfID, "unset")
	var errs []error
	if err := settings.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("raft timings: %w", err))
	}
	if !cfg.Raft.MuxEnabled {
		errs = append(errs, checkShardAddrs(cfg))
	}
	return errors.Join(errs...)
}

// checkShardAddrs checks the addresses of a node whose shards each have a
// listener. Shard i listens on the port of raft.bindAddr plus i and reaches the
// other nodes at theirs plus i. The shared listener of raft.muxEnabled asks for
// less: it derives no port and announces the entry of the node in raft.peers.
func checkShardAddrs(cfg *config.Config) error {
	var errs []error
	if host, _, err := net.SplitHostPort(cfg.Raft.BindAddr); err == nil {
		if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
			errs = append(errs, fmt.Errorf("raft.bindAddr %q is a wildcard address; without raft.muxEnabled it has to be the one the peers reach this node at", cfg.Raft.BindAddr))
		}
	}
	lastShard := 0
	if pc, err := cfg.Pebble(); err == nil { // else an error of cfg.Validate
		lastShard = pc.NumShards - 1
	}
	refused := refusedSettings(cfg)
	check := func(setting, addr string) {
		if _, err := bindAddrForShard(addr, lastShard); err != nil && refused[setting] == nil {
			errs = append(errs, fmt.Errorf("%s: %w", setting, err))
		}
	}
	check("raft.bindAddr", cfg.Raft.BindAddr)
	for _, id := range slices.Sorted(maps.Keys(cfg.Raft.Peers)) {
		check("raft.peers["+id+"]", cfg.Raft.Peers[id])
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Raft.PeerDialAddrs)) {
		check("raft.peerDialAddrs["+id+"]", cfg.Raft.PeerDialAddrs[id])
	}
	return errors.Join(errs...)
}

// refusedSettings returns the settings that cfg.Validate has an error for,
// each with the first one, so that one mistake is not reported twice.
func refusedSettings(cfg *config.Config) map[string]*config.ValueError {
	refused := make(map[string]*config.ValueError)
	var all interface{ Unwrap() []error }
	if errors.As(cfg.Validate(), &all) {
		for _, err := range all.Unwrap() {
			var invalid *config.ValueError
			if errors.As(err, &invalid) && refused[invalid.Key] == nil {
				refused[invalid.Key] = invalid
			}
		}
	}
	return refused
}

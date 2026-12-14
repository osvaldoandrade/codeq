// Package app is the former home of the server wiring.
//
// Deprecated: the wiring is an implementation detail and now lives in an
// internal package; cmd/server is the supported way to run codeq. These
// aliases keep existing importers compiling for one release and will then be
// removed (ADR 0001, epic #656).
package app

import (
	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// Application is the wired codeq process.
//
// Deprecated: see the package comment.
type Application = server.Application

// ApplicationOption configures an Application.
//
// Deprecated: see the package comment.
type ApplicationOption = server.ApplicationOption

// RaftGroupStatus reports the state of one Raft group.
//
// Deprecated: see the package comment.
type RaftGroupStatus = server.RaftGroupStatus

// NewApplication builds a codeq process that persists on Pebble.
//
// Deprecated: see the package comment.
func NewApplication(cfg *config.Config, opts ...ApplicationOption) (*Application, error) {
	return server.NewApplication(cfg, opts...)
}

// SetupMappings registers the HTTP routes on the application's engine.
//
// Deprecated: see the package comment.
func SetupMappings(application *Application) { server.SetupMappings(application) }

// WithProducerValidator sets a custom producer validator.
//
// Deprecated: see the package comment.
func WithProducerValidator(validator auth.Validator) ApplicationOption {
	return server.WithProducerValidator(validator)
}

// WithWorkerValidator sets a custom worker validator.
//
// Deprecated: see the package comment.
func WithWorkerValidator(validator auth.Validator) ApplicationOption {
	return server.WithWorkerValidator(validator)
}

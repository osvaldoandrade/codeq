package config

import "slices"

// Deprecation is a setting that a configuration has and should lose. Either a
// later release removes or ignores it, or a release has removed it and the
// server does without it, because the configuration asks for what the server
// does anyway.
type Deprecation struct {
	// Setting is its key in the configuration file.
	Setting string
	// Message is what the operator reads: which release removes the setting,
	// or removed it, and what to do.
	Message string
}

// Deprecations returns the deprecated settings that the configuration has. The
// server logs a warning for each one when it starts, and codeq-server
// --validate prints it. The release that removes a setting refuses to start with
// it, so the release that deprecates one adds it here (docs/compatibility.md).
// None is deprecated now. What is left is a setting that was removed, with a value
// that changes nothing.
func (c *Config) Deprecations() []Deprecation { return slices.Clone(c.superfluous) }

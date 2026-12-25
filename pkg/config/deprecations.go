package config

// Deprecation is a setting that a configuration has and should lose. Either it
// still works and a later release removes it, or a release has removed it and
// the server does without it, because the configuration asks for what the
// server does anyway.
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
// it when that would change what the server does, so the warning comes one
// release ahead (ADR 0017).
func (c *Config) Deprecations() []Deprecation {
	return c.superfluous
}

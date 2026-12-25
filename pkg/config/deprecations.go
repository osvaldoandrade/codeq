package config

// Deprecation is a setting that still works and that a later release removes.
type Deprecation struct {
	// Setting is its key in the configuration file.
	Setting string
	// Message says which release removes it and what to do before that.
	Message string
}

// Deprecations returns the deprecated settings that the configuration uses.
// The server logs a warning for each one when it starts and honors it as
// before. The release that removes a setting refuses to start with it, so the
// notice comes one release ahead (ADR 0017).
//
// A setting left at its zero value cannot be told from an absent one and is
// not reported.
func (c *Config) Deprecations() []Deprecation {
	var used []Deprecation
	if c.AllowProducerAsWorker {
		used = append(used, Deprecation{
			Setting: "allowProducerAsWorker",
			Message: "v0.7.0 removes it. It lets every token that may create tasks consume them too. " +
				"Give the worker scopes and eventTypes to the tokens that consume, then turn it off. " +
				"See https://github.com/osvaldoandrade/codeq/blob/main/docs/security/scopes.md",
		})
	}
	return used
}

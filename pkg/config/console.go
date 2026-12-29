package config

// ConsoleConfig is the web console (docs/console.md).
type ConsoleConfig struct {
	// Enabled serves the console at /console/ on the port of the HTTP API. It
	// is off unless set. The console can do nothing that the API does not
	// allow the same token, and yet what a server shows to a browser is for
	// its operator to decide. Env CONSOLE_ENABLED.
	Enabled bool `yaml:"enabled"`
}

// applyConsoleEnv reads the override of the console.
func applyConsoleEnv(env *environment, c *Config) {
	env.boolean(&c.Console.Enabled, "CONSOLE_ENABLED")
}

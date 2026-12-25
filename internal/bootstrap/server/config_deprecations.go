package server

// warnDeprecatedConfig logs one warning for each group of configuration keys
// that is set and that the next release removes. The server starts as before:
// the notice comes one release ahead of the refusal (ADR 0017), so it runs
// first and is logged even when a later startup step fails.
func (rt *pebbleRuntime) warnDeprecatedConfig() {
	for _, notice := range rt.cfg.Deprecations() {
		rt.logger.Warn(notice)
	}
}

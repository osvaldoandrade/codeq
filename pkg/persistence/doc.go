// Package persistence is a storage plugin contract that the server no longer
// consumes: codeq persists on Pebble and opens no registered provider.
//
// Deprecated: nothing in the server reads this registry. The package, its
// memory provider and its contract suite are kept for one release so existing
// importers keep compiling, and will then be removed (ADR 0001, epic #647).
package persistence

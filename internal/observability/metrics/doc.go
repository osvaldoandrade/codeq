// Package metrics declares and registers codeq's Prometheus collectors. Every
// label has a bounded number of values: a fixed set of them, or what Command
// leaves of those that clients make up. No token data, payload or error text is
// ever used as a label.
package metrics

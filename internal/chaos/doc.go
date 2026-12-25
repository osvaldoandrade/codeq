// Package chaos is the fault-injection harness of codeQ.
//
// It runs three server processes as a Raft cluster, drives producers and
// workers against them over HTTP while a nemesis kills, pauses and partitions
// nodes, and then checks what the clients saw against what the servers hold.
//
// The package itself contains the parts with no process or clock of their
// own, which the ordinary test run covers:
//
//   - History, the record of every client operation;
//   - Check, a pure function from a history and the final state of the
//     cluster to the invariants it violates;
//   - Proxy, a TCP relay the harness places on every link between two nodes
//     so that it can stall a link in one direction and delay it.
//
// The cluster, the workload and the scenarios are test files behind the
// build tag "chaos": `make test-chaos` runs them. See docs/resilience.md.
package chaos

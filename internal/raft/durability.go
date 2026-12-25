package raft

// DurableWrites reports whether the log, the stable store and the state machine
// of this voter sync every commit.
func (d *DB) DurableWrites() bool { return d.fsm.writer.Durable() }

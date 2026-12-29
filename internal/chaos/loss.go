package chaos

import "time"

// Loss is what the clients of a cluster lose when all its nodes are gone and it is
// restored from a backup.
type Loss struct {
	// Asked is when the request for the backup was sent, and Begun when its
	// answer began. The backup shows the cluster at some moment in between.
	Asked, Begun time.Time
	// Ended is when the last node of the cluster was gone.
	Ended time.Time
}

// After returns the history that the restored cluster has to agree with. Check
// then holds it to everything that was acknowledged before the backup or after the
// restore, and allows it nothing that nobody asked for.
//
// What was answered before the backup was asked for is in the backup, and what was
// sent once the last node was gone can only have reached the restored cluster: both
// stay as they are. What was sent after the backup and answered before the end has
// never happened to the restored cluster, and is left out. Of everything else that
// the lost cluster did not refuse, nobody can say whether the backup has it, so its
// outcome is unknown.
//
// A callback that was accepted then is in doubt for the same reason. One that was not
// is left out: a cluster that owes it sends it again.
//
// The faults of the lost cluster stay in the history, but the write that followed
// one may be among what is lost. So they expect no progress any more.
func (l Loss) After(ops []Op) []Op {
	kept := make([]Op, 0, len(ops))
	for _, op := range ops {
		switch {
		case op.Start.After(l.Ended):
		case op.Kind == KindFault:
			op.ExpectProgress = false
		case op.End.Before(l.Asked):
		case l.Has(&op), op.Kind == KindCallback && op.Outcome != Ack:
			continue
		case op.Kind == KindCallback:
			op.InDoubt = true
		case !op.Outcome.refused():
			op.Outcome = Unknown
		}
		kept = append(kept, op)
	}
	return kept
}

// Has reports whether an operation is lost for certain: it was sent after the
// backup, and answered by the cluster that ended.
func (l Loss) Has(op *Op) bool {
	return op.Start.After(l.Begun) && op.End.Before(l.Ended)
}

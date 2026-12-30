package auth

// The scopes a token may carry in Claims.Scopes. docs/security/scopes.md lists
// the routes each one opens. (Scope, the type, is something else: the state
// that the validators of one process share.)
const (
	// ScopeAdmin opens every administrative route for the tenant of the
	// token, like the role ADMIN. It does not include ScopeOperator.
	ScopeAdmin = "codeq:admin"
	// ScopeOperator opens what reaches across tenants. No other scope and no
	// role includes it, and it opens nothing for a single tenant. Give it to
	// the operators of the installation, never to a tenant.
	ScopeOperator = "codeq:operator"

	// The scopes below open one group of administrative routes each, for the
	// tenant of the token. A token may carry several.

	// ScopeSchedulesManage opens the recurring schedules.
	ScopeSchedulesManage = "codeq:schedules:manage"
	// ScopeQueuesRead opens the counters and the task listings of the queues, the
	// audit trail and the topics, for reading.
	ScopeQueuesRead = "codeq:queues:read"
	// ScopeQueuesManage opens pausing, resuming and purging a queue. Deleting a
	// subscription together with the tasks of its queue takes it as well.
	ScopeQueuesManage = "codeq:queues:manage"
	// ScopeDLQManage opens what requeues and what removes tasks, and the callbacks
	// that have not arrived.
	ScopeDLQManage = "codeq:dlq:manage"
	// ScopeTasksCancel lets a token cancel every task of its tenant. Without it
	// a token cancels the tasks it may create, which leaves out the reserved cf-
	// commands that its event types do not name.
	ScopeTasksCancel = "codeq:tasks:cancel"

	// ScopeTopicsManage opens the topic routes. It is reserved for the topic
	// controller of the platform: a token that carries it may carry no other
	// scope, and an external authority confirms every request
	// (docs/platform-topic-authority.md).
	ScopeTopicsManage = "codeq:topics:manage"
)

// The scopes of a worker, one per operation. A token that names at least one
// of them is a worker, whichever validator accepted it, unless it has a claim
// eventTypes that names no command. Claims.EventTypes restricts the commands
// it may claim: a token without the claim claims every command that is not
// reserved.
const (
	// ScopeClaim lets a worker claim tasks.
	ScopeClaim = "codeq:claim"
	// ScopeHeartbeat lets it extend a lease and report progress.
	ScopeHeartbeat = "codeq:heartbeat"
	// ScopeAbandon lets it give a task back.
	ScopeAbandon = "codeq:abandon"
	// ScopeNack lets it give a task back as failed.
	ScopeNack = "codeq:nack"
	// ScopeResult lets it submit results.
	ScopeResult = "codeq:result"
)

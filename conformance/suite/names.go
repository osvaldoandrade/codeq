package suite

// Names that the helpers of this package repeat. The tests write them out.
const (
	fieldCommand     = "command"
	fieldCommands    = "commands"
	fieldLease       = "leaseSeconds"
	claimAudience    = "aud"
	claimSubject     = "sub"
	claimExpiry      = "exp"
	claimScope       = "scope"
	fwdCommand       = "GENERATE_MASTER"
	fieldDeadLetters = "deadLetterTopicRef"
	completed        = "COMPLETED"
	scopeQueuesRead  = "codeq:queues:read"
	scopeSchedules   = "codeq:schedules:manage"
	scopeOperator    = "codeq:operator"
	scopeQueues      = "codeq:queues:manage"
	scopeDeadLetters = "codeq:dlq:manage"
	claimIssuedAt    = "iat"
	fieldPayload     = "payload"
	fieldMaxAttempts = "maxAttempts"
	fieldResult      = "result"
	scopeTopics      = "codeq:topics:manage"
	claimIssuer      = "iss"
	claimTenant      = "tid"
	fieldStatus      = "status"
	fieldTiers       = "priorityTiers"
)

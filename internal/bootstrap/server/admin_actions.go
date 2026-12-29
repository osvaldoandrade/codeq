package server

import (
	"net/http"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	audithttp "github.com/osvaldoandrade/codeq/internal/server/http/audit"
)

// adminActions gives every administrative write its action in the audit trail.
// The parameters of a path name the target of the action. A write that is
// registered under /v1/codeq/admin and is not here fails
// TestEveryAdminWriteHasAnAuditAction. The cancel is the one route of
// administrators outside of that prefix, because producers use it too.
//
// A transfer has two routes. The operator asks one node for it, and that node,
// which cannot write any more afterwards, asks the new leader on the other one to
// keep the record.
var adminActions = audithttp.Actions{
	"/v1/codeq/admin/topics/:topicName/subscriptions/:name": {http.MethodPut: audit.SubscriptionUpsert, http.MethodDelete: audit.SubscriptionDelete},

	"/v1/codeq/admin/topics/:topicName":           {http.MethodPut: audit.TopicUpsert, http.MethodDelete: audit.TopicDelete},
	"/v1/codeq/admin/schedules/:name":             {http.MethodPut: audit.ScheduleUpsert, http.MethodDelete: audit.ScheduleDelete},
	"/v1/codeq/admin/schedules/:name/run":         {http.MethodPost: audit.ScheduleRun},
	"/v1/codeq/admin/queues/:command/pause":       {http.MethodPost: audit.QueuePause},
	"/v1/codeq/admin/queues/:command/resume":      {http.MethodPost: audit.QueueResume},
	"/v1/codeq/admin/queues/:command/purge":       {http.MethodPost: audit.QueuePurge},
	"/v1/codeq/admin/tasks/:id":                   {http.MethodDelete: audit.TaskDelete},
	"/v1/codeq/admin/tasks/:id/requeue":           {http.MethodPost: audit.TaskRequeue},
	"/v1/codeq/admin/tasks/cleanup":               {http.MethodPost: audit.TaskCleanup},
	"/v1/codeq/admin/queues/:command/dlq/requeue": {http.MethodPost: audit.DLQRequeue},
	"/v1/codeq/admin/callbacks/:id/redeliver":     {http.MethodPost: audit.CallbackRedeliver},
	"/v1/codeq/admin/cluster/backup":              {http.MethodPost: audit.ClusterBackup},
	"/v1/codeq/admin/cluster/members":             {http.MethodPost: audit.ClusterMemberAdd},
	"/v1/codeq/admin/cluster/members/:id":         {http.MethodDelete: audit.ClusterMemberRemove},
	"/v1/codeq/admin/cluster/transfer":            {http.MethodPost: audit.ClusterTransfer},
	"/v1/codeq/admin/cluster/node/transferred":    {http.MethodPost: audit.ClusterTransfer},
	"/v1/codeq/tasks/:id/cancel":                  {http.MethodPost: audit.TaskCancel},
}

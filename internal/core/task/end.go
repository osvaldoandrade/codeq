package task

import "github.com/osvaldoandrade/codeq/pkg/domain"

// EndRecord describes how t ended when no worker submitted a result for it: its
// last delivery failed or came back, its last lease ran out, or somebody
// cancelled it. The result callback of such a task has this record, and whoever
// asks for the result of a dead-lettered task gets it too.
func EndRecord(t *domain.Task) domain.ResultRecord {
	ended := t.UpdatedAt
	if t.FinishedAt != nil {
		ended = *t.FinishedAt
	}
	return domain.ResultRecord{TaskID: t.ID, Status: t.Status, Error: t.Error, CompletedAt: ended}
}

package adminclient

import (
	"context"
	"iter"
	"net/http"
	"time"
)

// AuditRecord is an administrative action that changed something, or that the server
// refused.
type AuditRecord struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	TenantID string    `json:"tenantId"`
	// Actor is the subject of the token that acted.
	Actor string `json:"actor"`
	// Action is "<object>.<verb>", such as queue.purge. docs/audit.md of the server
	// lists them.
	Action string `json:"action"`
	// Target is what the action was for: a topic, a schedule, a command, a task or a
	// node, for example. It is empty for an action that is for all of them.
	Target    string `json:"target"`
	RequestID string `json:"requestId"`
	// Outcome is succeeded, refused, partial or unknown.
	Outcome string `json:"outcome"`
	// Code is the error code that the caller got, and empty after a success.
	Code string `json:"code,omitempty"`
	// VersionBefore and VersionAfter are those of a topic or a schedule, and 0 when it
	// did not exist.
	VersionBefore int64 `json:"versionBefore,omitempty"`
	VersionAfter  int64 `json:"versionAfter,omitempty"`
	// Detail has the facts that belong to the action, such as how many tasks it
	// deleted. A number in it is a json.Number.
	Detail map[string]any `json:"detail,omitempty"`
}

// AuditQuery selects audit records. The zero value selects all of the tenant.
type AuditQuery struct {
	// Since and Until bound the time: at or after Since, and before Until.
	Since, Until time.Time
	Action       string
	Actor        string
	Target       string
	// AllTenants asks for the records of every tenant. It needs the scope
	// codeq:operator.
	AllTenants bool
	Limit      int
	Cursor     string
}

// AuditPage is one page of audit records. NextCursor is empty on the last one. A page
// can be empty and still have one.
type AuditPage struct {
	Records    []*AuditRecord `json:"records"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

// ListAudit returns one page of the records of administrative actions, the newest
// first.
func (c *Client) ListAudit(ctx context.Context, q AuditQuery) (*AuditPage, error) {
	return fetch[AuditPage](ctx, c, request(http.MethodGet, "/v1/codeq/admin/audit").
		where("since", moment(q.Since)).
		where("until", moment(q.Until)).
		where("action", q.Action).
		where("actor", q.Actor).
		where("target", q.Target).
		where("allTenants", flag(q.AllTenants)).
		page(q.Limit, q.Cursor))
}

// Audit walks over the records of administrative actions, the newest first.
func (c *Client) Audit(ctx context.Context, q AuditQuery) iter.Seq2[*AuditRecord, error] {
	return walk(q.Cursor, func(cursor string) ([]*AuditRecord, string, error) {
		at := q
		at.Cursor = cursor
		page, err := c.ListAudit(ctx, at)
		if err != nil {
			return nil, "", err
		}
		return page.Records, page.NextCursor, nil
	})
}

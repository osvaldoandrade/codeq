package suite

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// Trail reads every record that token may see, the newest first.
func (s *Suite) Trail(token, query string) []adminclient.AuditRecord {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/admin/audit?limit=500"+query, token, nil)
	s.Expect(r, http.StatusOK, "", "read the trail")
	return RecordsOf(s.T, r.Raw)
}

// RecordsOf reads the records in an answer of the audit trail.
func RecordsOf(t *testing.T, body string) []adminclient.AuditRecord {
	t.Helper()
	var page adminclient.AuditPage
	if err := json.Unmarshal([]byte(body), &page); err != nil || page.NextCursor != "" {
		t.Fatalf("read the trail: %v in %s", err, body)
	}
	records := make([]adminclient.AuditRecord, len(page.Records))
	for i, record := range page.Records {
		records[i] = *record
	}
	return records
}

// ExpectDocumentedFacts holds the detail of each record to the row of its action.
func ExpectDocumentedFacts(t *testing.T, records []adminclient.AuditRecord) {
	t.Helper()
	rows, _ := DocumentedActions(t)
	for _, record := range records {
		for fact := range record.Detail {
			if !strings.Contains(rows[record.Action], "`"+fact+"`") {
				t.Errorf("docs/audit.md does not say that the detail of %s has %q", record.Action, fact)
			}
		}
	}
}

// AuditFields are the fields that a record can have.
var AuditFields = []string{"id", "at", "tenantId", "actor", "action", "target", "requestId", "outcome", "code", "versionBefore", "versionAfter", "detail"}

// actionRow matches the row of an action in the table of docs/audit.md.
var actionRow = regexp.MustCompile("(?m)^\\| `([a-z._]+)` \\| `[A-Z]+ /.*$")

// DocumentedActions reads the table of docs/audit.md. It returns the row of each action, and
// the actions in the order of the table.
func DocumentedActions(t *testing.T) (rows map[string]string, order []string) {
	t.Helper()
	document, err := os.ReadFile(shipped.Path("docs", "audit.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range AuditFields {
		if !strings.Contains(string(document), "`"+field+"`") {
			t.Errorf("docs/audit.md does not name the field %q of a record", field)
		}
	}
	rows = map[string]string{}
	for _, row := range actionRow.FindAllStringSubmatch(string(document), -1) {
		rows[row[1]], order = row[0], append(order, row[1])
	}
	return rows, order
}

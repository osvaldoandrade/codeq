package suite

import (
	"net/http"
	"net/url"
	"strconv"
)

// QueueList reads a list of queues to its last page, and returns the entries in the
// order they came in. more is empty, or parameters that begin with an "&".
func (s *Suite) QueueList(token, more string, limit int) []map[string]any {
	s.T.Helper()
	all, cursor := []map[string]any{}, ""
	for {
		page := s.Call(http.MethodGet, "/v1/codeq/admin/queues?limit="+strconv.Itoa(limit)+"&cursor="+url.QueryEscape(cursor)+more, token, nil)
		s.Expect(page, http.StatusOK, "", "a page of the queues")
		queues, _ := page.Body["queues"].([]any)
		if len(queues) > limit {
			s.T.Fatalf("a page of %d queues, asked for %d", len(queues), limit)
		}
		for _, q := range queues {
			entry, _ := q.(map[string]any)
			all = append(all, entry)
		}
		var goesOn bool
		if cursor, goesOn = page.Body["nextCursor"].(string); !goesOn {
			return all
		}
	}
}

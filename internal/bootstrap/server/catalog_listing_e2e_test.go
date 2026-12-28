package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// catalogListing is one of the two catalogs that an administrator lists.
type catalogListing struct {
	key    string // of the list in an answer, and the end of the path
	scope  string // all that a token needs to read the catalog
	remove string // the query of a request that deletes an entry
	// body is what stores an entry. Another version is another entry.
	body func(version int) map[string]any
}

var catalogListings = []catalogListing{
	{key: "topics", scope: auth.ScopeQueuesRead, remove: "?deletionPolicy=Delete", body: topicBody},
	{key: "schedules", scope: auth.ScopeSchedulesManage, body: func(version int) map[string]any {
		body := scheduleBody("listed")
		body[keyMaxAttempts] = version
		return body
	}},
}

func (l catalogListing) path() string { return pathAdmin + "/" + l.key }

// read returns the entries of an answer, as they are in it, and its cursor.
func (l catalogListing) read(t *testing.T, raw string) (entries []string, next string) {
	t.Helper()
	var page map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatalf("%s: %v in %s", l.key, err, raw)
	}
	var list []json.RawMessage
	if err := json.Unmarshal(page[l.key], &list); err != nil || list == nil {
		t.Fatalf("%s: %v in %s", l.key, err, raw)
	}
	for _, entry := range list {
		entries = append(entries, string(entry))
	}
	if cursor, found := page["nextCursor"]; found {
		if err := json.Unmarshal(cursor, &next); err != nil || next == "" {
			t.Fatalf("%s: the cursor %s, %v", l.key, cursor, err)
		}
	}
	return entries, next
}

// nameOf returns the name of an entry.
func (l catalogListing) nameOf(t *testing.T, entry string) string {
	t.Helper()
	var named struct{ Name, TopicName string }
	if err := json.Unmarshal([]byte(entry), &named); err != nil || named.Name+named.TopicName == "" {
		t.Fatalf("%s: no name in %s (%v)", l.key, entry, err)
	}
	return named.Name + named.TopicName
}

// An entry is in a listing as GET of the entry answers it, to a token that may do no
// more than read the catalog. One request without parameters gets a page of the
// default size of the topics, and every schedule, because that listing is older than
// its pages.
func TestCatalogListings(t *testing.T) {
	s := newBindingSuite(t)
	s.checked.Allow("limit") // the server reads 0 as none
	admin := s.adminToken(isoTenantA)
	names := []string{"a", "a-1", "a0", "b", "z"} // in the order of their bytes
	for _, l := range catalogListings {
		reader := s.scopedToken(isoTenantA, []string{l.scope}, nil)
		put := func(name string, version, status int) {
			t.Helper()
			s.expect(s.call(http.MethodPut, l.path()+"/"+name, admin, l.body(version)), status, "", l.key+": store "+name)
		}
		get := func(query string) ([]string, string) {
			t.Helper()
			r := s.call(http.MethodGet, l.path()+query, reader, nil)
			s.expect(r, http.StatusOK, "", l.key+query)
			return l.read(t, r.raw)
		}

		for i := range names {
			put(names[len(names)-1-i], 1, http.StatusCreated)
		}
		put("b", 2, http.StatusOK)
		var listed []string
		sizes := []int{}
		for cursor := ""; ; {
			page, next := get("?limit=2&cursor=" + cursor)
			listed, sizes = append(listed, page...), append(sizes, len(page))
			if next == "" {
				break
			}
			cursor = next
		}
		if !slices.Equal(sizes, []int{2, 2, 1}) {
			t.Fatalf("%s: pages of %d entries, want 2, 2 and 1", l.key, sizes)
		}
		for i, name := range names {
			if single := s.call(http.MethodGet, l.path()+"/"+name, reader, nil); listed[i] != single.raw {
				t.Errorf("%s: %s is listed as\n%s\nand read as\n%s", l.key, name, listed[i], single.raw)
			}
		}
		if !strings.Contains(listed[3], `"version":2,`) {
			t.Errorf("%s: %s is listed without its version", l.key, listed[3])
		}
		if all, next := get(""); next != "" || !slices.Equal(all, listed) {
			t.Errorf("%s: without parameters %q and the cursor %q, want %q", l.key, all, next, listed)
		}

		const stored = paging.DefaultSize + 1
		for i := len(names); i < stored; i++ {
			put(fmt.Sprintf("more-%03d", i), 1, http.StatusCreated)
		}
		if all, next := get(fmt.Sprintf("?limit=%d", paging.MaxSize)); len(all) != stored || next != "" {
			t.Errorf("%s: %d entries on the largest page and the cursor %q, want all %d", l.key, len(all), next, stored)
		}
		if page, next := get("?limit=0"); len(page) != paging.DefaultSize || next == "" {
			t.Errorf("%s: %d entries on a page of the default size and the cursor %q", l.key, len(page), next)
		}
		want, wantCursor := paging.DefaultSize, true
		if l.key == "schedules" {
			want, wantCursor = stored, false
		}
		if page, next := get(""); len(page) != want || (next != "") != wantCursor {
			t.Errorf("%s: %d entries without parameters and the cursor %q, want %d and a cursor: %t", l.key, len(page), next, want, wantCursor)
		}
	}
}

// TestCatalogListingsWhileTheCatalogsChange reads every page from another node of
// a cluster while topics and schedules come and go. A listing has each entry that
// is there all the time once, and no entry twice.
func TestCatalogListingsWhileTheCatalogsChange(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 2, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.ScheduleCatalog.Since())

	// In the order of the names, one that stays is next to one that does not.
	var kept, others []string
	for i := range 12 {
		kept = append(kept, fmt.Sprintf("entry-%02d-stays", i))
		others = append(others, fmt.Sprintf("entry-%02d-tries", i))
	}
	pages := 0
	list := func(l catalogListing, limit int) (names []string) {
		t.Helper()
		for cursor := ""; ; {
			r := c.call(pages%len(c.nodes), http.MethodGet, fmt.Sprintf("%s?limit=%d&cursor=%s", l.path(), limit, cursor), fwdToken, nil, nil)
			c.expect(r, http.StatusOK, "", "a page of the "+l.key)
			pages++
			entries, next := l.read(t, r.raw)
			for _, entry := range entries {
				names = append(names, l.nameOf(t, entry))
			}
			if next == "" {
				return names
			}
			cursor = next
		}
	}
	for _, l := range catalogListings {
		for i, name := range kept {
			wait.Until(t, 20*time.Second, "a leader for "+name, func() bool {
				return c.call(i%len(c.nodes), http.MethodPut, l.path()+"/"+name, fwdToken, l.body(1), nil).status < 300
			})
		}
		for node := range c.nodes {
			wait.Until(t, wait.DefaultTimeout, "the "+l.key+" on "+c.nodes[node].id, func() bool {
				all, _ := l.read(t, c.call(node, http.MethodGet, l.path(), fwdToken, nil, nil).raw)
				return len(all) == len(kept)
			})
		}
	}

	done := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for i := 0; ; i++ {
			for _, l := range catalogListings {
				select {
				case <-done:
					return
				default:
				}
				// Three of the others are there at a time, and four for a moment.
				next, oldest := others[i%len(others)], others[(i+len(others)-3)%len(others)]
				err := c.write(i%len(c.nodes), http.MethodPut, l.path()+"/"+next, l.body(1))
				if err == nil {
					err = c.write(i%len(c.nodes), http.MethodDelete, l.path()+"/"+oldest+l.remove, nil)
				}
				if err != nil {
					t.Errorf("change the %s: %v", l.key, err)
					return
				}
			}
		}
	})
	defer writer.Wait()
	defer close(done)

	listings := 0
	seen := map[string]bool{}
	wait.Until(t, 60*time.Second, "20 listings of each, and to see every entry of the writer in one", func() bool {
		listings++
		for _, l := range catalogListings {
			names := list(l, 2+listings%4)
			if !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
				t.Fatalf("a listing of the %s is out of order or has an entry twice: %q", l.key, names)
			}
			for _, name := range names {
				seen[l.key+"/"+name] = true
			}
			if there := slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(kept, name) }); !slices.Equal(there, kept) {
				t.Fatalf("a listing of the %s has %q of the entries that never went, want %q", l.key, there, kept)
			}
		}
		return listings >= 20 && len(seen) == len(catalogListings)*(len(kept)+len(others))
	})
	t.Logf("%d listings of each catalog, %d pages", listings, pages)
}

// write sends a write and returns what went wrong. Unlike call it never ends the
// test, so a goroutine of a test may use it. That no leader takes the write is
// nothing wrong: it is not stored then.
func (c *fwdCluster) write(node int, method, path string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, c.nodes[node].server.URL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	resp, err := noRedirectClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 && !strings.Contains(string(answer), fwdUnavailable) {
		return fmt.Errorf("status %d %s", resp.StatusCode, answer)
	}
	return nil
}

package cli

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// server gives the answers of a block one after the other, and the last one for good.
type server struct {
	*httptest.Server
	t       *testing.T
	answers []answer

	mu  sync.Mutex
	got []string // the method, the URI and the body of each request
}

// answer is what becomes of one request.
type answer struct {
	status int
	body   string
	// kind is the type of the body.
	kind string
	// location is where the server sends the client instead.
	location string
	// late is how long the server takes.
	late time.Duration
	// cut breaks the connection off.
	cut bool
}

const nobody = "nobody"

// answersOf returns what texts say. "200 {}" is an answer with its status and its body, where
// {id} is the ID that the command has made for the request. "backup" is an answer with a
// backup, and "307 http://other" a redirect. "40s 200 {}" is an answer that takes its time,
// and "cut" a connection that breaks once the request is sent.
func answersOf(t *testing.T, texts ...string) []answer {
	t.Helper()
	all := make([]answer, len(texts))
	for i, text := range texts {
		a := &all[i]
		a.kind = "application/json"
		first, rest, _ := strings.Cut(text, " ")
		if late, err := time.ParseDuration(first); err == nil {
			a.late = late
			first, rest, _ = strings.Cut(rest, " ")
		}
		var err error
		switch a.status, err = strconv.Atoi(first); {
		case first == "backup":
			a.status, a.body, a.kind = http.StatusOK, aBackup(t), "application/x-tar"
		case first == "cut":
			a.cut = true
		case err != nil:
			t.Fatalf("%q is no answer", text)
		case a.status/100 == 3:
			a.location = rest
		default:
			a.body = rest
		}
	}
	return all
}

// aBackup returns a backup of a cluster with two shards, in which each has a result of 1 MiB.
func aBackup(t *testing.T) string {
	t.Helper()
	file, err := os.Open("testdata/backup.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	unpacked, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := io.ReadAll(unpacked)
	if err != nil {
		t.Fatal(err)
	}
	return string(backup)
}

func startServer(t *testing.T, answers []answer) *server {
	t.Helper()
	s := &server{t: t, answers: answers}
	s.Server = httptest.NewUnstartedServer(s)
	// A client sends a request again by itself when a connection that it kept breaks.
	s.Config.SetKeepAlivesEnabled(false)
	s.Start()
	t.Cleanup(s.Close)
	return s
}

// someID matches an ID as the clients make them.
var someID = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.got = append(s.got, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
	number := len(s.got)
	s.mu.Unlock()
	if len(s.answers) == 0 {
		s.t.Errorf("the command asks %s %s, and the transcript has no request", r.Method, r.URL.Path)
		return
	}
	a := s.answers[min(number, len(s.answers))-1]
	select {
	case <-time.After(a.late):
	case <-r.Context().Done():
		return
	}
	if a.cut {
		s.cut(w)
		return
	}
	a.body = strings.ReplaceAll(a.body, "{id}", someID.FindString(string(body)))
	a.head(w.Header())
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// cut resets the connection of a request.
func (s *server) cut(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		s.t.Error(err)
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

// head writes the header of an answer of codeQ.
func (a *answer) head(header http.Header) {
	header.Set("X-Request-Id", "r-1")
	if a.body != "" {
		header.Set("Content-Type", a.kind)
	}
	if a.location != "" {
		header.Set("Location", a.location)
	}
	if a.status == http.StatusUnauthorized {
		header.Set("WWW-Authenticate", "Bearer")
	}
	var refusal struct {
		Error             string
		RetryAfterSeconds int
	}
	_ = json.Unmarshal([]byte(a.body), &refusal)
	if wait, passes := domain.RetryAfter(&domain.Error{Code: refusal.Error}); passes {
		header.Set("Retry-After", strconv.Itoa(max(refusal.RetryAfterSeconds, int(wait.Seconds()))))
	}
}

// requests returns what the server was asked.
func (s *server) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

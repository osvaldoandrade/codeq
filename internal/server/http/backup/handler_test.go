package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	backupapp "github.com/osvaldoandrade/codeq/internal/application/backup"
	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var record = clusterversion.State{ID: "cluster-a", Version: 1}

// shard is a shard whose state has the cluster record and results of 1 MiB each,
// as many as size says.
type shard struct {
	leader string
	size   int
}

func (s shard) Leader() (string, bool) { return s.leader, s.leader == "n1" }

func (s shard) Capture(context.Context) (backupapp.View, error) { return s, nil }

func (shard) Position() (index, term uint64)         { return 0, 0 }
func (shard) Cluster() (clusterversion.State, error) { return record, nil }
func (shard) Close() error                           { return nil }

func (s shard) Write(w io.Writer) error {
	stream, err := statestream.NewWriter(w)
	if err != nil {
		return err
	}
	if err := stream.Add([]byte(statestream.ClusterKey), record.Encode()); err != nil {
		return err
	}
	value := make([]byte, 1<<20)
	for i := range s.size {
		if err := stream.Add([]byte(statestream.Prefix+"results/"+strings.Repeat("a", i)), value); err != nil {
			return err
		}
	}
	return stream.End()
}

// node serves the backups of a node, whose clients may pause for idle.
func node(t *testing.T, idle time.Duration, shards ...backupapp.Shard) (url string, service *backupapp.Service) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	service = backupapp.NewService(context.Background(), backupapp.Options{Shards: shards, CreatedBy: archive.Build{Version: "test"}})
	engine := gin.New()
	engine.POST("/", NewHandler(service, idle).Take)
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	return server.URL, service
}

func TestTheAnswerIsTheArchive(t *testing.T) {
	url, _ := node(t, wait.DefaultTimeout, shard{leader: "n1", size: 10})
	resp, err := http.Post(url, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/x-tar" {
		t.Fatalf("answered %d with %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	m, err := archive.Verify(t.Context(), resp.Body)
	if err != nil || m.ClusterID != record.ID || m.Bytes() < 10<<20 {
		t.Fatalf("the archive has the manifest %+v, %v", m, err)
	}
}

// A client that keeps its connection and reads nothing would keep the state of
// the capture on the disk for ever.
func TestAClientThatStopsReadingLosesItsBackup(t *testing.T) {
	url, service := node(t, 100*time.Millisecond, shard{leader: "n1", size: 1000})
	resp, err := http.Post(url, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	begin := make([]byte, 10)
	if _, err := io.ReadFull(resp.Body, begin); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, wait.DefaultTimeout, "the end of the backup", func() bool {
		next, err := service.Begin(context.Background(), "")
		if err == nil {
			next.Close()
		}
		return err == nil
	})
	var cut *archive.IncompleteError
	if _, err := archive.Verify(t.Context(), io.MultiReader(bytes.NewReader(begin), resp.Body)); !errors.As(err, &cut) {
		t.Fatalf("what the client has got is an archive with the error %v", err)
	}
}

func TestABackupThatCannotBeginIsRefusedWithACode(t *testing.T) {
	for name, tc := range map[string]struct {
		leaders []string
		busy    bool
		status  int
		code    *domain.Error
		detail  string
	}{
		"another one is running":    {leaders: []string{"n1"}, busy: true, status: http.StatusConflict, code: domain.ErrBackupInProgress},
		"the leadership is divided": {leaders: []string{"n1", "n2"}, status: http.StatusConflict, code: domain.ErrLeadershipSplit, detail: `[{"shard":0,"nodeId":"n1"},{"shard":1,"nodeId":"n2"}]`},
		"nobody leads":              {leaders: []string{""}, status: http.StatusServiceUnavailable, code: domain.ErrLeaderUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			shards := make([]backupapp.Shard, len(tc.leaders))
			for i, leader := range tc.leaders {
				shards[i] = shard{leader: leader}
			}
			url, service := node(t, wait.DefaultTimeout, shards...)
			if tc.busy {
				running, err := service.Begin(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				defer running.Close()
			}
			resp, err := http.Post(url, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			var answer struct {
				domain.Error
				Leaders json.RawMessage `json:"leaders"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || answer.Code != tc.code.Code || string(answer.Leaders) != tc.detail {
				t.Fatalf("answered %d %+v, want %d %s with the leaders %s", resp.StatusCode, answer, tc.status, tc.code.Code, tc.detail)
			}
		})
	}
}

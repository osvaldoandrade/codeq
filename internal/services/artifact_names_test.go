package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/providers"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// inlineArtifact is an artifact that the server stores.
func inlineArtifact(name string) domain.ArtifactIn {
	return domain.ArtifactIn{Name: name, ContentBase64: "bG9n"}
}

// TestInlineArtifactsStayWithTheirResult: a name is a path in the directory of the
// result, however it is written, and the answer has it as the worker wrote it.
func TestInlineArtifactsStayWithTheirResult(t *testing.T) {
	longest := strings.Repeat("d", 255) + "/" + strings.Repeat("é", 127) + "f"
	names := map[string]string{ // to the file in the directory of the result
		longest: longest, "logs-old/out.txt": "logs-old/out.txt", "logs.txt": "logs.txt",
		"log.txt": "log.txt", "logs/out.txt": "logs/out.txt", "a b.txt": "a b.txt", ".hidden": ".hidden",
		"..data": "..data", "a..b/c..": "a..b/c..", "relatório.txt": "relatório.txt",
		"/abs.txt": "abs.txt", "./dot.txt": "dot.txt", "twice//out.txt": "twice/out.txt", "x/../up.txt": "up.txt", "last/": "last",
	}
	stores, items := claimedBatch(t, 1)
	id, req, root := items[0].TaskID, items[0].SubmitResultRequest, t.TempDir()
	svc := NewResultsService(stores.results, providers.NewLocalUploader(root), nil, slog.Default(), time.Now, time.UTC)
	for name := range names {
		req.Artifacts = append(req.Artifacts, inlineArtifact(name))
	}
	record, err := svc.Submit(context.Background(), id, req)
	if err != nil || len(record.Artifacts) != len(names) {
		t.Fatalf("Submit: %+v, %v; want %d artifacts", record, err, len(names))
	}
	for _, artifact := range record.Artifacts {
		file, known := names[artifact.Name]
		if want := filepath.Join(root, "results", id, file); !known || artifact.URL != "file://"+want {
			t.Errorf("the artifact %q is at %s, want %s", artifact.Name, artifact.URL, want)
		} else if content, err := os.ReadFile(want); err != nil || string(content) != "log" {
			t.Errorf("%s has %q (%v), want log", want, content, err)
		}
	}
}

// TestAWrongArtifactNameStoresNothing: one name that leaves the result, that is
// empty or that no file can have refuses the result before the other artifacts are
// stored. The worker keeps the task.
func TestAWrongArtifactNameStoresNothing(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	uploads, req := &uploadCounter{}, items[0].SubmitResultRequest
	svc := NewResultsService(stores.results, uploads, nil, slog.Default(), time.Now, time.UTC)
	for _, name := range []string{"..", "../log.txt", "/../log.txt", "logs/../../log.txt", "", ".", "/", "logs/..", "log\x00.txt"} {
		req.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt"), inlineArtifact(name)}
		if _, err := svc.Submit(context.Background(), items[0].TaskID, req); !errors.Is(err, domain.ErrInvalidRequest) {
			t.Fatalf("a result with the artifact %q: %v, want invalid_request", name, err)
		}
	}
	if uploads.n != 0 {
		t.Errorf("%d artifacts were stored", uploads.n)
	}
	if task, err := stores.tasks.Get(context.Background(), items[0].TaskID); err != nil || task.Status != domain.StatusInProgress {
		t.Errorf("the task is %+v, %v; want it in progress", task, err)
	}
}

// TestANameThatNoFileCanHaveIsRefused: the answer says which artifact it is and what
// is wrong with its name, for a result alone and in a batch. Nothing is stored.
func TestANameThatNoFileCanHaveIsRefused(t *testing.T) {
	const eachPart, inAll = "use at most 255 bytes for each part of the path", "use at most 3072 bytes"
	stores, items := claimedBatch(t, 1)
	id, req, uploads := items[0].TaskID, items[0].SubmitResultRequest, &uploadCounter{}
	svc := NewResultsService(stores.results, uploads, nil, slog.Default(), time.Now, time.UTC)
	long := strings.Repeat("a", 256)
	for _, tc := range []struct {
		names             []string
		wrong, saysOfThat string
	}{
		{[]string{"log.txt", long}, long[:255] + "…", eachPart},
		{[]string{long + "/log.txt", "log.txt"}, long[:255] + "…", eachPart},
		{[]string{strings.Repeat("é", 128)}, strings.Repeat("é", 127) + "…", eachPart}, // bytes count, not letters
		{[]string{nameOfLength(3073)}, nameOfLength(255) + "…", inAll},
		{[]string{"logs", "logs/out.txt"}, "logs", `it is the directory of the artifact "logs/out.txt"`},
		{[]string{"logs/out.txt", "logs"}, "logs", `it is the directory of the artifact "logs/out.txt"`},
		{[]string{"a/b/c/d.txt", "x.txt", "/a//b/"}, "/a//b/", `it is the directory of the artifact "a/b/c/d.txt"`},
	} {
		req.Artifacts = nil
		for _, name := range tc.names {
			req.Artifacts = append(req.Artifacts, inlineArtifact(name))
		}
		want := fmt.Sprintf("invalid_request: artifact %q: invalid 'name' (%s)", tc.wrong, tc.saysOfThat)
		for _, way := range bothWaysToSubmit() {
			if _, err := way.run(svc, id, req); !errors.Is(err, domain.ErrInvalidRequest) || err.Error() != want {
				t.Errorf("%s, the artifacts %.40q: %v, want %s", way.name, tc.names, err, want)
			}
		}
	}
	if task, err := stores.tasks.Get(context.Background(), id); uploads.n != 0 || err != nil || task.Status != domain.StatusInProgress {
		t.Errorf("%d artifacts were stored and the task is %+v (%v); want none and in progress", uploads.n, task, err)
	}
}

// nameOfLength returns the beginning, n bytes, of a path whose parts have 250 bytes.
func nameOfLength(n int) string {
	return strings.Repeat(strings.Repeat("d", 250)+"/", n/251+1)[:n]
}

// TestWhatAFileSystemKeepsIsStored: names at the limits, which are for the clean name,
// and names that only look like the directory of another one.
func TestWhatAFileSystemKeepsIsStored(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	id, req, dir := items[0].TaskID, items[0].SubmitResultRequest, t.TempDir()
	svc := NewResultsService(stores.results, providers.NewLocalUploader(dir), nil, slog.Default(), time.Now, time.UTC)
	files := map[string]string{ // from the name to the file in the directory of the result
		nameOfLength(3072): nameOfLength(3072), strings.Repeat("./", 3072) + "deep": "deep",
		"logs": "logs", "./logs": "logs", "logs-old/out.txt": "logs-old/out.txt", "log/s": "log/s", "a/logs/out.txt": "a/logs/out.txt",
	}
	for name := range files {
		req.Artifacts = append(req.Artifacts, inlineArtifact(name))
	}
	if _, err := svc.Submit(context.Background(), id, req); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	stored, err := os.OpenRoot(filepath.Join(dir, "results", id)) // macOS opens no path of more than 1 KiB at once
	if err != nil {
		t.Fatal(err)
	}
	defer stored.Close()
	for name, file := range files {
		if content, err := stored.ReadFile(file); err != nil || string(content) != "log" {
			t.Errorf("the artifact %.40q has %q (%v), want log", name, content, err)
		}
	}
}

// TestAFileOfAResultIsStoredOnce: artifacts that are the same file are not written at
// the same time, and the file has the content of the last one. The result keeps all of
// them, in the order of the request.
func TestAFileOfAResultIsStoredOnce(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	id, req, dir := items[0].TaskID, items[0].SubmitResultRequest, t.TempDir()
	stored := &countedStore{Uploader: providers.NewLocalUploader(dir)}
	svc := NewResultsService(stores.results, stored, nil, slog.Default(), time.Now, time.UTC)
	var want []domain.ArtifactOut
	contents := map[string]string{} // of each file
	for i, a := range []struct{ name, file string }{
		{"log.txt", "log.txt"}, {"out/a", "out/a"}, {"./log.txt", "log.txt"}, {"b", "b"}, {"log.txt", "log.txt"}, {"out//a", "out/a"},
	} {
		content := strings.Repeat(a.name, 10-i)
		contents[a.file] = content
		req.Artifacts = append(req.Artifacts, domain.ArtifactIn{Name: a.name, ContentBase64: base64.StdEncoding.EncodeToString([]byte(content))})
		want = append(want, domain.ArtifactOut{Name: a.name, URL: "file://" + filepath.Join(dir, "results", id, a.file)})
	}
	record, err := svc.Submit(context.Background(), id, req)
	if err != nil || !slices.Equal(record.Artifacts, want) {
		t.Fatalf("Submit: %+v, %v; want the artifacts %+v", record, err, want)
	}
	if n := stored.n.Load(); n != int64(len(contents)) {
		t.Errorf("%d files were stored, want each of the %d once", n, len(contents))
	}
	for file, content := range contents {
		if got, err := os.ReadFile(filepath.Join(dir, "results", id, file)); err != nil || string(got) != content {
			t.Errorf("%s has %q (%v), want %q", file, got, err, content)
		}
	}
}

// countedStore counts the files that it stores.
type countedStore struct {
	providers.Uploader
	n atomic.Int64
}

func (s *countedStore) UploadBytes(ctx context.Context, objectPath, contentType string, data []byte) (string, error) {
	s.n.Add(1)
	return s.Uploader.UploadBytes(ctx, objectPath, contentType, data)
}

// TestTheNameOfALinkedArtifactIsFree: the server stores nothing under it, so it is
// taken as it is.
func TestTheNameOfALinkedArtifactIsFree(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	uploads, req := &uploadCounter{}, items[0].SubmitResultRequest
	svc := NewResultsService(stores.results, uploads, nil, slog.Default(), time.Now, time.UTC)
	var want []domain.ArtifactOut
	for _, name := range []string{"https://example.com/log.txt", "The log: 1/2", "../log.txt", "/", "", strings.Repeat("a", 5000), "logs", "logs/out.txt"} {
		req.Artifacts = append(req.Artifacts, domain.ArtifactIn{Name: name, URL: "https://example.com/log.txt"})
		want = append(want, domain.ArtifactOut{Name: name, URL: "https://example.com/log.txt"})
	}
	record, err := svc.Submit(context.Background(), items[0].TaskID, req)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if !slices.Equal(record.Artifacts, want) || uploads.n != 0 {
		t.Errorf("artifacts %+v and %d uploads, want %+v and none", record.Artifacts, uploads.n, want)
	}
}

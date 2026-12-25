package services

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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
	names := map[string]string{ // to the file in the directory of the result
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

// TestTheNameOfALinkedArtifactIsFree: the server stores nothing under it, so it is
// taken as it is.
func TestTheNameOfALinkedArtifactIsFree(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	uploads, req := &uploadCounter{}, items[0].SubmitResultRequest
	svc := NewResultsService(stores.results, uploads, nil, slog.Default(), time.Now, time.UTC)
	var want []domain.ArtifactOut
	for _, name := range []string{"https://example.com/log.txt", "The log: 1/2", "../log.txt", "/", ""} {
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

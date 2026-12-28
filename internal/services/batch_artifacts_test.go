package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestArtifactsReachTheResult: a result keeps its artifacts, alone and in a batch.
// The answer, the stored result and the callback have them.
func TestArtifactsReachTheResult(t *testing.T) {
	report := domain.ArtifactIn{Name: "the report", URL: "https://example.com/report"}
	for kind, artifacts := range map[string][]domain.ArtifactIn{
		"linked": {report}, "inline": {inlineArtifact("log.txt")}, "both": {report, inlineArtifact("log.txt")},
	} {
		for _, way := range bothWaysToSubmit() {
			t.Run(kind+" "+way.name, func(t *testing.T) {
				stores, items := claimedBatch(t, 1)
				id, req, callbacks := items[0].TaskID, items[0].SubmitResultRequest, &captureCallback{}
				svc := NewResultsService(stores.results, &mockResultsUploader{}, callbacks, slog.Default(), time.Now, time.UTC)
				req.Artifacts = artifacts
				var want []domain.ArtifactOut
				for _, a := range artifacts {
					if a.URL == "" {
						a.URL = "https://example.com/results/" + id + "/" + a.Name
					}
					want = append(want, domain.ArtifactOut{Name: a.Name, URL: a.URL})
				}

				answer, err := way.run(svc, id, req)
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				stored, _, err := svc.Get(context.Background(), id)
				sent := callbacks.snapshot()
				if err != nil || len(sent) != 1 {
					t.Fatalf("the stored result is %+v (%v), with %d callbacks", stored, err, len(sent))
				}
				for place, got := range map[string][]domain.ArtifactOut{"answer": answer.Artifacts, "stored result": stored.Artifacts, "callback": sent[0].rec.Artifacts} {
					if !slices.Equal(got, want) {
						t.Errorf("the %s has the artifacts %+v, want %+v", place, got, want)
					}
				}
			})
		}
	}
}

// TestArtifactsOfABatchRefuseOnlyTheirResult: a result whose artifacts are refused
// keeps no other one of the batch from being stored, and none of its artifacts is.
func TestArtifactsOfABatchRefuseOnlyTheirResult(t *testing.T) {
	stores, items := claimedBatch(t, 5)
	items[1].SubmitResultRequest.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt"), inlineArtifact("../log.txt")}
	items[2].SubmitResultRequest.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt"), {Name: "out.txt", ContentBase64: "no base64"}}
	items[3].SubmitResultRequest.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt")}
	items[3].SubmitResultRequest.WorkerID = "somebody-else"
	items[4].SubmitResultRequest.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt")}
	uploads := &uploadCounter{}
	svc := NewResultsService(stores.results, uploads, nil, slog.Default(), time.Now, time.UTC)

	out, err := svc.BatchSubmit(context.Background(), items)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	for i, want := range []error{nil, domain.ErrInvalidRequest, domain.ErrInvalidRequest, domain.ErrNotLeaseOwner, nil} {
		task, err := stores.tasks.Get(context.Background(), items[i].TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(out[i].Err, want) || (out[i].Result != nil) != (want == nil) || (task.Status == domain.StatusCompleted) != (want == nil) {
			t.Errorf("item %d is answered with %+v and its task is %s, want the error %v", i, out[i], task.Status, want)
		}
	}
	if uploads.n != 1 {
		t.Errorf("%d artifacts were stored, want the one of the last item", uploads.n)
	}
	// The same refusal when no item of the batch is stored.
	if out, err := svc.BatchSubmit(context.Background(), items[1:3]); err != nil || out[0].Err == nil || out[1].Err == nil {
		t.Errorf("a batch of refused results: %+v, %v; want an error for each item and none for the batch", out, err)
	}
}

// lastFirst ends the upload of first.txt after the one of last.txt.
type lastFirst struct{ stored chan struct{} }

func (u lastFirst) UploadBytes(_ context.Context, objectPath, _ string, _ []byte) (string, error) {
	if strings.HasSuffix(objectPath, "/first.txt") {
		<-u.stored
	} else {
		close(u.stored)
	}
	return "https://example.com/" + objectPath, nil
}

// TestArtifactsKeepTheOrderOfTheRequest: linked and inline ones, whichever upload
// ends first.
func TestArtifactsKeepTheOrderOfTheRequest(t *testing.T) {
	for _, way := range bothWaysToSubmit() {
		stores, items := claimedBatch(t, 1)
		svc := NewResultsService(stores.results, lastFirst{stored: make(chan struct{})}, nil, slog.Default(), time.Now, time.UTC)
		req := items[0].SubmitResultRequest
		req.Artifacts = []domain.ArtifactIn{inlineArtifact("first.txt"), {Name: "a link", URL: "https://example.com/report"}, {Name: "nothing"}, inlineArtifact("last.txt")}
		answer, err := way.run(svc, items[0].TaskID, req)
		if err != nil {
			t.Fatalf("%s: %v", way.name, err)
		}
		files := "https://example.com/results/" + items[0].TaskID
		want := []domain.ArtifactOut{{Name: "first.txt", URL: files + "/first.txt"}, {Name: "a link", URL: "https://example.com/report"}, {Name: "last.txt", URL: files + "/last.txt"}}
		if !slices.Equal(answer.Artifacts, want) {
			t.Errorf("%s: the artifacts are %+v, want %+v", way.name, answer.Artifacts, want)
		}
	}
}

// TestARefusedResultStoresNoArtifact: what a result says is checked before its
// artifacts are stored.
func TestARefusedResultStoresNoArtifact(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	uploads, right := &uploadCounter{}, items[0].SubmitResultRequest
	right.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt")}
	svc := NewResultsService(stores.results, uploads, nil, slog.Default(), time.Now, time.UTC)
	failedWithoutError, unknownStatus, brokenContent := right, right, right
	failedWithoutError.Status, unknownStatus.Status = domain.StatusFailed, "DONE"
	brokenContent.Artifacts = append(slices.Clone(right.Artifacts), domain.ArtifactIn{Name: "out.txt", ContentBase64: "no base64"})
	for name, req := range map[string]domain.SubmitResultRequest{"FAILED without an error": failedWithoutError, "unknown status": unknownStatus, "broken content": brokenContent} {
		for _, way := range bothWaysToSubmit() {
			if _, err := way.run(svc, items[0].TaskID, req); !errors.Is(err, domain.ErrInvalidRequest) {
				t.Errorf("%s, %s: %v, want invalid_request", name, way.name, err)
			}
		}
	}
	if uploads.n != 0 {
		t.Errorf("the refused results stored %d artifacts", uploads.n)
	}
}

// TestAFailedUploadRefusesTheResult: the worker keeps the task. A batch without any
// other result fails as a whole, as it does when the store fails.
func TestAFailedUploadRefusesTheResult(t *testing.T) {
	stores, items := claimedBatch(t, 2)
	many := &items[0].SubmitResultRequest
	for n := range 20 {
		many.Artifacts = append(many.Artifacts, inlineArtifact(fmt.Sprintf("%d.txt", n)))
	}
	svc := NewResultsService(stores.results, &mockResultsUploader{shouldFail: true}, nil, slog.Default(), time.Now, time.UTC)
	for _, way := range bothWaysToSubmit() {
		if _, err := way.run(svc, items[0].TaskID, items[0].SubmitResultRequest); err == nil {
			t.Errorf("%s: the result is stored without its artifacts", way.name)
		}
	}
	if out, err := svc.BatchSubmit(context.Background(), items); err != nil || out[0].Err == nil || out[1].Err != nil {
		t.Errorf("a batch with another result: %+v, %v; want only the first item refused", out, err)
	}
	if task, err := stores.tasks.Get(context.Background(), items[0].TaskID); err != nil || task.Status != domain.StatusInProgress {
		t.Errorf("the task is %+v, %v; want it in progress", task, err)
	}
}

// noLeader is a store whose node does not lead.
type noLeader struct{ repository.ResultRepository }

func (noLeader) RequireCurrentLeader(context.Context, string) error {
	return domain.ErrLeaderUnavailable
}

// TestABatchWithArtifactsNeedsTheLeader: nothing is stored on another node, and
// the error is that of the whole batch, so that the transport can forward it.
func TestABatchWithArtifactsNeedsTheLeader(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	items[0].SubmitResultRequest.Artifacts = []domain.ArtifactIn{inlineArtifact("log.txt")}
	uploads := &uploadCounter{}
	svc := NewResultsService(noLeader{stores.results}, uploads, nil, slog.Default(), time.Now, time.UTC)
	if out, err := svc.BatchSubmit(context.Background(), items); !errors.Is(err, domain.ErrLeaderUnavailable) || !errors.Is(out[0].Err, domain.ErrLeaderUnavailable) || uploads.n != 0 {
		t.Errorf("batch: %+v, %v, with %d uploads; want leader_unavailable and none", out, err, uploads.n)
	}
}

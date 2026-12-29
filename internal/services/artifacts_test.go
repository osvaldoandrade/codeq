package services

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestArtifactsReachTheResult: a result keeps its artifacts, alone and in a batch, in
// the order of the request. The answer, the stored result and the callback have them.
// One without a link says nothing about a file, and is left out.
func TestArtifactsReachTheResult(t *testing.T) {
	const files = "https://files.example/"
	for _, way := range bothWaysToSubmit() {
		t.Run(way.name, func(t *testing.T) {
			stores, items := claimedBatch(t, 1)
			id, req, callbacks := items[0].TaskID, items[0].SubmitResultRequest, &captureCallback{}
			svc := NewResultsService(stores.results, callbacks, slog.Default(), time.Now, time.UTC)
			req.Artifacts = []domain.ArtifactIn{{Name: "the report", URL: files + "report"}, {Name: "nothing"}, {Name: "a log", URL: files + "log"}}
			want := []domain.ArtifactOut{{Name: "the report", URL: files + "report"}, {Name: "a log", URL: files + "log"}}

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

// TestTheNameOfAnArtifactIsFree: the server stores nothing under it, so it is taken as
// it is.
func TestTheNameOfAnArtifactIsFree(t *testing.T) {
	stores, items := claimedBatch(t, 1)
	req := items[0].SubmitResultRequest
	svc := NewResultsService(stores.results, nil, slog.Default(), time.Now, time.UTC)
	var want []domain.ArtifactOut
	for _, name := range []string{"https://example.com/log.txt", "The log: 1/2", "../log.txt", "/", "", strings.Repeat("a", 5000), "logs", "logs/out.txt"} {
		req.Artifacts = append(req.Artifacts, domain.ArtifactIn{Name: name, URL: "https://example.com/log.txt"})
		want = append(want, domain.ArtifactOut{Name: name, URL: "https://example.com/log.txt"})
	}
	record, err := svc.Submit(context.Background(), items[0].TaskID, req)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if !slices.Equal(record.Artifacts, want) {
		t.Errorf("artifacts %+v, want %+v", record.Artifacts, want)
	}
}

package producerclient

import (
	"errors"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestRefusalCarriesTheCodeOfTheServer(t *testing.T) {
	err := refusal(&producerpb.CreateAck{Code: "task_id_conflict", ErrorMessage: "task_id_conflict: the task ID is taken"})
	if !errors.Is(err, domain.ErrTaskIDConflict) || domain.CodeOf(err) != "task_id_conflict" || err.Error() != "task_id_conflict: the task ID is taken" {
		t.Fatalf("refusal = %v (code %q)", err, domain.CodeOf(err))
	}
	var refused *domain.Error
	if !errors.As(err, &refused) || refused.Message != "the task ID is taken" {
		t.Fatalf("refusal = %+v; want the message without the code", refused)
	}
	// A code this client does not know still reaches the caller.
	if err := refusal(&producerpb.CreateAck{Code: "out_of_paper", ErrorMessage: "out_of_paper: come back later"}); domain.CodeOf(err) != "out_of_paper" {
		t.Fatalf("unknown code: %v", err)
	}
	// A server that predates the code field.
	if err := refusal(&producerpb.CreateAck{ErrorMessage: "command is required"}); err.Error() != "command is required" || errors.As(err, &refused) {
		t.Fatalf("refusal of an older server: %v", err)
	}
}

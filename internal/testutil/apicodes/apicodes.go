// Package apicodes has the exported error of every code of the API, for the tests of
// those who return them.
package apicodes

import (
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Errors returns the errors by their codes. It fails the test when the API has a code
// that is missing here.
func Errors(tb testing.TB) map[string]*domain.Error {
	tb.Helper()
	all := []*domain.Error{
		domain.ErrInvalidRequest, domain.ErrUnauthorized, domain.ErrForbidden, domain.ErrBindingScopeDenied,
		domain.ErrRouteNotAllowed, domain.ErrEventTypeNotAllowed, domain.ErrWebhookNotAllowed, domain.ErrNotLeaseOwner,
		domain.ErrBatchRefused, domain.ErrNotFound, domain.ErrTaskNotFound, domain.ErrTaskInProgress,
		domain.ErrTaskNotInProgress, domain.ErrTaskAlreadyFinished, domain.ErrCancelNotRequested, domain.ErrTaskNotInDLQ,
		domain.ErrIdempotencyConflict, domain.ErrTaskIDConflict, domain.ErrTopicInUse, domain.ErrTaskExpired,
		domain.ErrPayloadTooLarge, domain.ErrValidationFailed, domain.ErrRateLimited, domain.ErrQueueFull,
		domain.ErrQuotaExceeded, domain.ErrStorageCapacity, domain.ErrAbsoluteExpiryCapacity, domain.ErrInternal,
		domain.ErrLeaderForwardInterrupted, domain.ErrLeaderUnavailable, domain.ErrNotLeader, domain.ErrAuthUnavailable,
		domain.ErrFeatureUnavailable, domain.ErrNotReady, domain.ErrLeaderForwardTimeout, domain.ErrOutcomeUnknown,
		domain.ErrMemberRefused, domain.ErrQuorumAtRisk, domain.ErrMemberNotReady, domain.ErrBackupInProgress,
		domain.ErrLeadershipSplit, domain.ErrSubscriptionInUse, domain.ErrPublishIncomplete,
	}
	codes := domain.ErrorCodes()
	errs := make(map[string]*domain.Error, len(all))
	for _, err := range all {
		errs[err.Code] = err
		if !slices.Contains(codes, err.Code) {
			tb.Errorf("%s is no code of the API", err.Code)
		}
	}
	for _, code := range codes {
		if errs[code] == nil {
			tb.Errorf("package apicodes has no error for the code %s", code)
		}
	}
	return errs
}

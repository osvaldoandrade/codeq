package middleware

import (
	"cmp"
	"errors"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// WorkerAuthMiddleware authenticates the worker routes. It accepts a token of
// the worker validator, and one of the producer validator that is a worker by
// what it carries (authclaims.IsWorker). Either must name its subject: over
// HTTP that is the worker, the one who holds a lease (ADR 0018 rule 2).
func WorkerAuthMiddleware(workerValidator, producerValidator auth.Validator) gin.HandlerFunc {
	if workerValidator == nil {
		return func(c *gin.Context) {
			apierror.Write(c, errNoWorkerValidator)
		}
	}

	return func(c *gin.Context) {
		claims, err := authenticateWorker(c, workerValidator, producerValidator)
		if err != nil {
			abortAuthFailure(c, err)
			return
		}
		if !authorizeBindingScope(c, claims) {
			return
		}
		if strings.TrimSpace(claims.Subject) == "" {
			apierror.Write(c, errMissingSubject)
			return
		}
		c.Set("workerClaims", claims)

		tenantID, err := extractTenantID(claims)
		if err != nil {
			apierror.Write(c, errTenantClaims)
			return
		}
		c.Set("tenantID", tenantID)

		c.Next()
	}
}

// authenticateWorker returns the claims a request to a worker route works with,
// or the reason why its token is no worker's.
func authenticateWorker(c *gin.Context, workerValidator, producerValidator auth.Validator) (*auth.Claims, error) {
	header := c.GetHeader("Authorization")
	claims, err := validateBearer(c.Request.Context(), workerValidator, header)
	if err != nil {
		return workerFromProducer(c, header, producerValidator, err)
	}
	if claims.HasScope(auth.ScopeTopicsManage) {
		return nil, errTopicController
	}
	// A binding-scoped worker token is judged only by the binding contract; the
	// producer validator is not asked about it.
	if authclaims.RequiresBindingScope(claims) {
		return claims, nil
	}
	if err := validateWorkerShape(claims); err != nil {
		return workerFromProducer(c, header, producerValidator, err)
	}
	return claims, nil
}

// validateWorkerShape returns the answer to a token of the worker validator
// that is no worker's, and nil for one that is. authclaims.Lacks decides, as it
// does for the worker stream.
func validateWorkerShape(claims *auth.Claims) error {
	return notAWorker(authclaims.Lacks(claims))
}

// notAWorker returns the fixed answer that says what a token lacks, and nil for
// a token that lacks nothing.
func notAWorker(lacks error) error {
	switch {
	case lacks == nil:
		return nil
	case errors.Is(lacks, authclaims.NoCommands):
		return errNoCommands
	case errors.Is(lacks, authclaims.NoScope):
		return errMissingScope
	default:
		return errNoWorkerScope
	}
}

// workerFromProducer decides on a token that the worker validator did not
// accept, for the reason workerErr. When the producer validator accepts it,
// authclaims.IsWorker says whether it works, under its own claims.
func workerFromProducer(c *gin.Context, header string, producerValidator auth.Validator, workerErr error) (*auth.Claims, error) {
	claims, err := validateWith(c.Request.Context(), producerValidator, header)
	if err != nil {
		// An unavailable validator is 503 (ADR 0014); refusals keep the
		// worker validator's fixed message.
		return nil, auth.PreferUnavailable(workerErr, err)
	}
	if claims.HasScope(auth.ScopeTopicsManage) {
		return nil, errTopicController
	}
	if authclaims.RequiresBindingScope(claims) {
		RecordBindingDenial("producer_promotion", routeLabel(c))
		return nil, workerErr
	}
	if authclaims.IsWorker(claims) {
		return claims, nil
	}
	// The token is valid, so the answer says what it lacks, unless the worker
	// validator could not decide about it.
	return nil, auth.PreferUnavailable(missingForWorker(claims), workerErr)
}

// missingForWorker says what a valid token lacks to be a worker's, with the
// codes the same token gets when the worker validator is the one to accept it.
// A token that authclaims.IsWorker turned down and that lacks none of those
// names no worker scope.
func missingForWorker(claims *auth.Claims) error {
	return cmp.Or(validateWorkerShape(claims), error(errNoWorkerScope))
}

func GetWorkerClaims(c *gin.Context) (*auth.Claims, bool) {
	v, ok := c.Get("workerClaims")
	if !ok {
		return nil, false
	}
	claims, ok := v.(*auth.Claims)
	return claims, ok
}

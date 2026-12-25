package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// WorkerAuthMiddleware authenticates the worker routes. It accepts a token of
// the worker validator, and one of the producer validator that is a worker by
// what it carries (authclaims.WorkerClaims). Either must name its subject: over
// HTTP that is the worker, the one who holds a lease (ADR 0018 rule 2).
func WorkerAuthMiddleware(workerValidator, producerValidator auth.Validator, cfg *config.Config) gin.HandlerFunc {
	if workerValidator == nil {
		return func(c *gin.Context) {
			apierror.Write(c, errNoWorkerValidator)
		}
	}

	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		claims, err := validateBearer(c.Request.Context(), workerValidator, header)
		if err == nil && claims.HasScope(auth.ScopeTopicsManage) {
			apierror.Write(c, errTopicController)
			return
		}
		// A binding-scoped worker token is judged only by the binding
		// contract; the producer validator is not asked about it.
		if err == nil && !authclaims.RequiresBindingScope(claims) {
			err = validateWorkerShape(claims)
		}
		if err != nil {
			claims, err = workerFromProducer(c, header, producerValidator, cfg, err)
		}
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

func validateWorkerShape(claims *auth.Claims) error {
	if len(claims.EventTypes) == 0 {
		return errMissingEventTypes
	}
	if len(claims.Scopes) == 0 {
		return errMissingScope
	}
	return nil
}

// workerFromProducer decides on a token that the worker validator did not
// accept, for the reason workerErr. When the producer validator accepts it,
// authclaims.WorkerClaims says under which claims it works, if it does.
func workerFromProducer(c *gin.Context, header string, producerValidator auth.Validator, cfg *config.Config, workerErr error) (*auth.Claims, error) {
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
	promote, audience := false, ""
	if cfg != nil {
		promote, audience = cfg.AllowProducerAsWorker, cfg.WorkerAudience
	}
	if worker := authclaims.WorkerClaims(claims, promote, audience); worker != nil {
		return worker, nil
	}
	// The token is valid, so the answer says what it lacks, unless the worker
	// validator could not decide about it.
	return nil, auth.PreferUnavailable(missingForWorker(claims), workerErr)
}

// missingForWorker says what a valid token lacks to be a worker's, with the
// codes the same token gets when the worker validator is the one to accept it.
func missingForWorker(claims *auth.Claims) error {
	switch {
	case commandgrant.FromEventTypes(claims.EventTypes).Empty():
		return errMissingEventTypes
	case len(claims.Scopes) == 0:
		return errMissingScope
	default:
		return errNoWorkerScope
	}
}

func GetWorkerClaims(c *gin.Context) (*auth.Claims, bool) {
	v, ok := c.Get("workerClaims")
	if !ok {
		return nil, false
	}
	claims, ok := v.(*auth.Claims)
	return claims, ok
}

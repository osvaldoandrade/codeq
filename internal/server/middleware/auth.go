package middleware

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// roleHeader is the request header the development shortcut reads.
const roleHeader = "X-Role"

// roleHeaderAllowed reports whether devAllowRoleHeader is on.
func roleHeaderAllowed(cfg *config.Config) bool {
	return cfg != nil && cfg.DevAllowRoleHeader
}

// AuthMiddleware creates producer authentication middleware with the provided validator
func AuthMiddleware(validator auth.Validator, cfg *config.Config) gin.HandlerFunc {
	if validator == nil {
		return func(c *gin.Context) {
			apierror.Write(c, errNoProducerValidator)
		}
	}
	return func(c *gin.Context) {
		claims, err := validateBearer(c.Request.Context(), validator, c.GetHeader("Authorization"))
		if err != nil {
			abortAuthFailure(c, err)
			return
		}
		if !authorizeBindingScope(c, claims) {
			return
		}
		tenantID, err := extractTenantID(claims)
		if err != nil {
			apierror.Write(c, errTenantClaims)
			return
		}
		if claims.HasScope(auth.ScopeTopicsManage) && !authorizeTopicController(c, cfg, claims, tenantID) {
			apierror.Write(c, errTopicController)
			return
		}
		setProducerContext(c, cfg, claims, tenantID)
		c.Next()
	}
}

// The answers to a token that was refused. Only these are told to a client;
// every other error of a validator is answered with errInvalidToken, so the
// body never carries verifier internals (JWKS URL, dial errors, issuer values).
var (
	errMissingAuthorization = domain.ErrUnauthorized.Withf("missing Authorization header")
	errInvalidAuthorization = domain.ErrUnauthorized.Withf("invalid Authorization header (use 'Bearer <token>')")
	errInvalidToken         = domain.ErrUnauthorized.Withf("invalid token")
)

// The answers to a valid token that does not allow the request.
var (
	errTenantClaims    = domain.ErrForbidden.Withf("invalid tenant claims")
	errTopicController = domain.ErrForbidden.Withf("a topic-controller token does not allow this request")
	errMissingSubject  = domain.ErrForbidden.Withf("a worker token must name its subject")
)

// The answers to a valid token that is no worker's. They say what the token
// lacks in the words of authclaims, which the worker stream uses too.
var (
	errNoCommands    = domain.ErrForbidden.Withf("%s", authclaims.NoCommands)
	errMissingScope  = domain.ErrForbidden.Withf("%s", authclaims.NoScope)
	errNoWorkerScope = domain.ErrForbidden.Withf("%s", authclaims.NoWorkerScope)
)

// A server without a validator refuses every token, and says why in its log.
var (
	errNoProducerValidator = errors.New("producer validator not configured")
	errNoWorkerValidator   = errors.New("worker validator not configured")
)

// validateBearer validates the bearer token; ctx bounds any key-set refresh
// the validator waits for (ADR 0014).
func validateBearer(ctx context.Context, validator auth.Validator, authHeader string) (*auth.Claims, error) {
	if strings.TrimSpace(authHeader) == "" {
		return nil, errMissingAuthorization
	}
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return nil, errInvalidAuthorization
	}
	return auth.ValidateContext(ctx, validator, parts[1])
}

// abortAuthFailure answers auth_unavailable with Retry-After when the token
// could not be evaluated (no usable key set, ADR 0014) and one of the fixed
// answers above when it was refused. Neither path accepts the request.
func abortAuthFailure(c *gin.Context, err error) {
	if retry, ok := auth.RetryAfter(err); ok {
		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(retry.Seconds()))))
		apierror.Write(c, domain.ErrAuthUnavailable)
		return
	}
	apierror.Write(c, publicRefusal(err))
}

func publicRefusal(err error) error {
	for _, fixed := range []error{errMissingAuthorization, errInvalidAuthorization, errNoCommands, errMissingScope, errNoWorkerScope, errTopicController} {
		if errors.Is(err, fixed) {
			return fixed
		}
	}
	return errInvalidToken
}

func setProducerContext(c *gin.Context, cfg *config.Config, claims *auth.Claims, tenantID string) {
	c.Set("userClaims", claims)
	email := strings.TrimSpace(claims.Email)
	if email == "" {
		email = strings.TrimSpace(claims.Subject)
	}
	c.Set("userEmail", email)

	role := authclaims.Role(claims)
	// A request header names the role only when the operator turned the
	// development shortcut on (ADR 0018 rule 7): nothing that widens access
	// follows from a default, the environment name included. Binding-scoped
	// tokens never acquire a role from a request header.
	if role == "" && roleHeaderAllowed(cfg) && !authclaims.RequiresBindingScope(claims) {
		role = strings.ToUpper(strings.TrimSpace(c.GetHeader(roleHeader)))
	}
	if role == "" {
		role = "USER"
	}
	c.Set("userRole", role)

	c.Set("tenantID", tenantID)
}

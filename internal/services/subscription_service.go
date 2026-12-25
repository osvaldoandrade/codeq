package services

import (
	"context"
	"net/url"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// SubscriptionService manages the callback subscriptions of workers. A
// subscription belongs to the tenant of the token that created it (ADR
// 0018): only that tenant renews it and only its tasks notify it.
type SubscriptionService interface {
	// Create stores a subscription of tenantID for eventTypes.
	Create(ctx context.Context, tenantID, callbackURL string, eventTypes []domain.Command, deliveryMode string, groupID string, ttlSeconds int, minIntervalSeconds int) (*domain.Subscription, error)
	// Heartbeat extends a subscription of tenantID. A subscription of
	// another tenant fails with the code of domain.ErrNotFound, as an
	// unknown one does.
	Heartbeat(ctx context.Context, tenantID, id string, ttlSeconds int) (*domain.Subscription, error)
}

type subscriptionService struct {
	repo     repository.SubscriptionRepository
	webhooks WebhookPolicy
}

// NewSubscriptionService builds the subscription service over repo. webhooks
// is the outbound policy a callback URL must pass; nil checks only that the
// URL is an absolute http(s) one.
func NewSubscriptionService(repo repository.SubscriptionRepository, webhooks WebhookPolicy) SubscriptionService {
	return &subscriptionService{repo: repo, webhooks: webhooks}
}

// Subscriptions the service refuses with invalid_request.
var (
	errTenantRequired      = domain.ErrInvalidRequest.Withf("tenant is required")
	errCallbackURLRequired = domain.ErrInvalidRequest.Withf("'callbackUrl' is required")
	errInvalidCallbackURL  = domain.ErrInvalidRequest.Withf("invalid 'callbackUrl' (use an absolute http or https URL)")
	errGroupIDRequired     = domain.ErrInvalidRequest.Withf("'groupId' is required when 'deliveryMode' is group")
	errInvalidDeliveryMode = domain.ErrInvalidRequest.Withf("invalid 'deliveryMode' (use fanout, group or hash)")
)

// Delivery modes of a subscription.
const (
	deliveryFanout = "fanout"
	deliveryGroup  = "group"
	deliveryHash   = "hash"
)

// Create validates and stores a subscription of tenantID. The tenant comes
// from the caller's token; a subscription without one could match no task,
// so it is refused.
func (s *subscriptionService) Create(ctx context.Context, tenantID, callbackURL string, eventTypes []domain.Command, deliveryMode string, groupID string, ttlSeconds int, minIntervalSeconds int) (*domain.Subscription, error) {
	if tenantID == "" {
		return nil, errTenantRequired
	}
	if err := validCallbackURL(callbackURL); err != nil {
		return nil, err
	}
	if s.webhooks != nil {
		if err := s.webhooks.Check(callbackURL); err != nil {
			return nil, err
		}
	}
	deliveryMode, err := validDelivery(deliveryMode, groupID)
	if err != nil {
		return nil, err
	}
	if len(eventTypes) == 0 {
		eventTypes = []domain.Command{domain.CmdGenerateMaster, domain.CmdGenerateCreative}
	}

	sub := domain.Subscription{
		TenantID:           tenantID,
		CallbackURL:        callbackURL,
		EventTypes:         eventTypes,
		DeliveryMode:       deliveryMode,
		GroupID:            groupID,
		MinIntervalSeconds: minIntervalSeconds,
	}
	return s.repo.Create(ctx, sub, ttlSeconds)
}

// validCallbackURL requires an absolute http(s) URL.
func validCallbackURL(callbackURL string) error {
	if callbackURL == "" {
		return errCallbackURLRequired
	}
	u, err := url.Parse(callbackURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errInvalidCallbackURL
	}
	return nil
}

// validDelivery returns the delivery mode to store, fanout when none is
// given, or the reason the mode and group cannot be used together.
func validDelivery(deliveryMode, groupID string) (string, error) {
	switch deliveryMode {
	case "":
		return deliveryFanout, nil
	case deliveryFanout, deliveryHash:
		return deliveryMode, nil
	case deliveryGroup:
		if groupID == "" {
			return "", errGroupIDRequired
		}
		return deliveryMode, nil
	default:
		return "", errInvalidDeliveryMode
	}
}

// Heartbeat extends a subscription of tenantID.
func (s *subscriptionService) Heartbeat(ctx context.Context, tenantID, id string, ttlSeconds int) (*domain.Subscription, error) {
	return s.repo.Heartbeat(ctx, id, tenantID, ttlSeconds)
}

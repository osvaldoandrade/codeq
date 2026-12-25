package domain

import "time"

// Subscription asks codeq to call CallbackURL when tasks of EventTypes become
// ready, at most once per MinIntervalSeconds, until ExpiresAt. Subscriptions are
// deprecated, and v0.9.0 removes them and this type. A claim that waits and a
// worker stream take their place (docs/worker-subscriptions.md).
type Subscription struct {
	ID string `json:"id"`
	// TenantID is the tenant of the token that created the subscription.
	// Only tasks of this tenant notify it. A subscription stored without a
	// tenant (by a release up to v0.5.15) matches no task and cannot be
	// renewed: it expires by its TTL.
	TenantID           string    `json:"tenantId,omitempty"`
	CallbackURL        string    `json:"callbackUrl"`
	EventTypes         []Command `json:"eventTypes"`
	DeliveryMode       string    `json:"deliveryMode"`
	GroupID            string    `json:"groupId,omitempty"`
	MinIntervalSeconds int       `json:"minIntervalSeconds"`
	ExpiresAt          time.Time `json:"expiresAt"`
	CreatedAt          time.Time `json:"createdAt"`
}

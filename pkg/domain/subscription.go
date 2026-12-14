package domain

import "time"

// Subscription asks codeq to call CallbackURL when tasks of EventTypes become
// ready, at most once per MinIntervalSeconds, until ExpiresAt.
type Subscription struct {
	ID                 string    `json:"id"`
	CallbackURL        string    `json:"callbackUrl"`
	EventTypes         []Command `json:"eventTypes"`
	DeliveryMode       string    `json:"deliveryMode"`
	GroupID            string    `json:"groupId,omitempty"`
	MinIntervalSeconds int       `json:"minIntervalSeconds"`
	ExpiresAt          time.Time `json:"expiresAt"`
	CreatedAt          time.Time `json:"createdAt"`
}

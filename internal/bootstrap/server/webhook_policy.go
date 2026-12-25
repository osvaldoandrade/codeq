package server

import (
	"fmt"
	"time"

	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// webhookTimeout bounds one callback or notification request.
const webhookTimeout = 15 * time.Second

// newWebhookPolicy builds the outbound policy from the webhooks settings. An
// invalid setting is an error that names it.
func newWebhookPolicy(cfg *config.Config) (*webhookpolicy.Policy, error) {
	policy, err := webhookpolicy.New(webhookpolicy.Config{
		AllowedSchemes:      cfg.Webhooks.AllowedSchemes,
		AllowedHosts:        cfg.Webhooks.AllowedHosts,
		DenyPrivateNetworks: cfg.Webhooks.DenyPrivate(),
	})
	if err != nil {
		return nil, fmt.Errorf("webhooks.%w", err)
	}
	return policy, nil
}

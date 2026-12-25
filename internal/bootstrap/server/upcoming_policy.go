package server

import (
	"context"
	"log/slog"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// maxAnnouncedTopics bounds the lines of one start. The count of the rest is
// logged too.
const maxAnnouncedTopics = 50

type topicLister interface {
	Topics(ctx context.Context) ([]queuetopic.Topic, error)
}

// announcePolicyEnforcement logs one warning for each topic whose tasks
// v0.7.0 will treat differently, because it applies policy fields that this
// release only stores. The release that changes behavior comes one release
// after its notice (ADR 0017). It reads the catalog once, at startup; a
// failure is logged and never stops the start.
func announcePolicyEnforcement(ctx context.Context, logger *slog.Logger, catalog topicLister, serverMaxAttempts int) {
	all, err := catalog.Topics(ctx)
	if err != nil {
		logger.Warn("could not read the topics to announce what v0.7.0 changes for them", "err", err)
		return
	}
	exists := make(map[string]bool, len(all))
	for _, topic := range all {
		exists[topic.TopicID] = true
	}
	affected := 0
	for _, topic := range all {
		deadLetter := queuetopic.PhysicalID(topic.TenantID, topic.Policy.DeadLetterTopicRef)
		fields := topic.NotYetEnforced(serverMaxAttempts, exists[deadLetter])
		if len(fields) == 0 {
			continue
		}
		affected++
		if affected > maxAnnouncedTopics {
			continue
		}
		logger.Warn("v0.7.0 will apply policy fields of this topic that this release only stores, see UPGRADING.md",
			"event", "codeq_upcoming_topic_policy", "tenantId", topic.TenantID, "topic", topic.TopicName, "fields", strings.Join(fields, ","))
	}
	if more := affected - maxAnnouncedTopics; more > 0 {
		logger.Warn("v0.7.0 will apply the policy of more topics than are listed here",
			"event", "codeq_upcoming_topic_policy", "more", more)
	}
}

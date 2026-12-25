package pebble

import (
	"context"
	"encoding/json"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// Topics returns every topic of every tenant, in key order, as this node holds
// them. It is for the operator's log at startup; no request path calls it. An
// entry that cannot be decoded is left out: TopicStore.Get reports it to
// whoever asks for that topic.
func (d *DB) Topics(ctx context.Context) ([]queuetopic.Topic, error) {
	prefix := []byte(topicKeyPrefix)
	it, err := d.Iter(prefix, prefixUpper(prefix))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var topics []queuetopic.Topic
	for valid := it.First(); valid; valid = it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var topic queuetopic.Topic
		if json.Unmarshal(it.Value(), &topic) == nil && topic.TopicID == string(it.Key()[len(prefix):]) {
			topics = append(topics, topic)
		}
	}
	return topics, it.Error()
}

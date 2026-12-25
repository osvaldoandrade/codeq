package pebble

import (
	"context"
	"errors"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TopicPolicyReader is the consumer-owned canonical policy boundary. One
// catalog is shared by local shards; no task payload can select its authority.
type TopicPolicyReader interface {
	Get(context.Context, string, string) (queuetopic.Topic, error)
}

// SetTopicPolicyReader must run before requests/reapers start, like AttachReplicator.
func (d *DB) SetTopicPolicyReader(reader TopicPolicyReader) { d.policyReader = reader }

// SetPolicyDefaults sets what applies to a queue without a topic, and to
// every value a topic leaves open. Like SetTopicPolicyReader it must run
// before requests and reapers start.
func (d *DB) SetPolicyDefaults(defaults queuetopic.Policy) { d.policyDefaults = defaults }

// SetPolicyEnforcement sets how the store asks whether the cluster enforces
// topic policies. Releases before v0.7.0 store them and apply the rules of
// absolute expiry only, and while the answer is no this store does the same.
// The question is asked for every task, so it has to be cheap; the answer may
// turn from no to yes at any time, and never back. Call it before requests and
// reapers start.
func (d *DB) SetPolicyEnforcement(enabled func() bool) { d.enforcement = enabled }

func (d *DB) enforcesPolicies() bool { return d.enforcement != nil && d.enforcement() }

// queuePolicy is the policy a queue works under: what its topic says, and the
// defaults of the server for the rest.
type queuePolicy struct {
	queuetopic.Policy
	hasTopic bool
}

// policyFor returns the policy of the queue that a command of a tenant names.
// Everything on the task path that depends on a policy asks here. The answer
// costs a map lookup once the catalog has read the topic (TopicStore.Get), so
// a create or a claim can ask for each task. The caller must not change what
// the policy points to.
func (d *DB) policyFor(ctx context.Context, cmd domain.Command, tenant string) (queuePolicy, error) {
	topic, found, err := d.queueTopic(ctx, cmd, tenant)
	if err != nil {
		return queuePolicy{}, err
	}
	return queuePolicy{Policy: topic.WithDefaults(d.policyDefaults), hasTopic: found}, nil
}

// queueTopic returns what the topic of a queue says that the cluster applies,
// or the zero Policy and false for a queue without one.
//
// Commands that differ in case only name one queue, because its keys are in
// lower case, and so are the names of topics. An enforced policy therefore
// holds for all of them. The rules of absolute expiry were always looked up
// under the command as it is written, and stay like that.
func (d *DB) queueTopic(ctx context.Context, cmd domain.Command, tenant string) (queuetopic.Policy, bool, error) {
	name := topicOf(cmd, tenant)
	if !d.enforcesPolicies() {
		policy, found, err := d.topicPolicy(ctx, tenant, name)
		return policy.Unenforced(), found, err
	}
	queue := strings.ToLower(name)
	policy, found, err := d.topicPolicy(ctx, tenant, queue)
	if queue != name {
		policy.AbsoluteExpiry, policy.VisibilityFloor = false, nil
	}
	return policy, found, err
}

// topicPolicy reads the policy of a topic of the tenant, or the zero Policy
// and false when there is no such topic.
func (d *DB) topicPolicy(ctx context.Context, tenant, name string) (queuetopic.Policy, bool, error) {
	if d.policyReader == nil {
		return queuetopic.Policy{}, false, nil
	}
	topic, err := d.policyReader.Get(ctx, tenant, name)
	if _, missing := errors.AsType[*queuetopic.NotFoundError](err); missing {
		return queuetopic.Policy{}, false, nil
	}
	if err != nil {
		return queuetopic.Policy{}, false, err
	}
	if topic.TenantID != tenant || topic.TopicName != name {
		return queuetopic.Policy{}, false, errors.New("topic policy identity mismatch")
	}
	return topic.Policy, true, nil
}

// topicOf returns the name of the topic of a command within its tenant. A
// command may carry the tenant in front, separated by a dot.
func topicOf(cmd domain.Command, tenant string) string {
	if rest, ok := strings.CutPrefix(string(cmd), tenant); ok {
		if name, ok := strings.CutPrefix(rest, "."); ok {
			return name
		}
	}
	return string(cmd)
}

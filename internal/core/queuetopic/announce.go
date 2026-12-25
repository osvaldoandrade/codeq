package queuetopic

// NotYetEnforced names the policy fields that this release stores without
// applying them and that v0.7.0 applies to the tasks of the topic, in the
// order of Policy. It leaves out a field whose value changes nothing: the
// attempts a task gets anyway, tiers that allow every priority, no limit on
// consumers. serverMaxAttempts is what a task without its own value gets
// today; deadLetterExists tells whether the topic that deadLetterTopicRef
// names is in the catalog, without which the reference has no effect.
func (t Topic) NotYetEnforced(serverMaxAttempts int, deadLetterExists bool) []string {
	var fields []string
	if !allowsEveryPriority(t.Policy.PriorityTiers) {
		fields = append(fields, fieldPriorityTiers)
	}
	if t.Policy.MaxAttempts != serverMaxAttempts {
		fields = append(fields, fieldMaxAttempts)
	}
	// Tasks with absolute expiry are not routed: the copy would outlive them.
	if deadLetterExists && t.Policy.DeadLetterTopicRef != "" && !t.Policy.AbsoluteExpiry {
		fields = append(fields, fieldDeadLetter)
	}
	// With absolute expiry the retention is applied already.
	if t.Policy.RetentionSeconds > 0 && !t.Policy.AbsoluteExpiry {
		fields = append(fields, fieldRetention)
	}
	if t.Policy.MaxConsumers > 0 {
		fields = append(fields, fieldMaxConsumers)
	}
	return fields
}

// allowsEveryPriority reports whether tiers hold every priority a task can
// have, 0 to 9.
func allowsEveryPriority(tiers []int) bool {
	seen := 0
	for _, tier := range tiers {
		if tier >= 0 && tier < maxPriorityTiers {
			seen++
		}
	}
	return seen == maxPriorityTiers
}

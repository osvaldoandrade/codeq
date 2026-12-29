package pebble

import (
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

// The quotas as codeq_quota_refused_total names them, by their settings.
const (
	quotaTasks         = "maxQueuedPerQueue"
	quotaSchedules     = "maxSchedulesPerTenant"
	quotaTopics        = "maxTopicsPerTenant"
	quotaSubscriptions = "maxSubscriptionsPerTopic"
)

// countRefusal returns err, the answer of a quota, and counts it if it is a
// refusal.
func countRefusal(quota string, err error) error {
	if err != nil {
		metrics.QuotaRefusedTotal.WithLabelValues(quota).Inc()
	}
	return err
}

// countOfTenant returns how many entries of a catalog belong to a tenant. The
// keys of a catalog are its prefix, the tenant, a '.' and a name, and a tenant
// has no '.' in it.
func countOfTenant(db database, catalog, tenantID string) (int64, error) {
	prefix := []byte(catalog + tenantID + ".")
	it, err := db.Iter(prefix, prefixUpper(prefix))
	if err != nil {
		return 0, err
	}
	defer it.Close()
	n := int64(0)
	for valid := it.First(); valid; valid = it.Next() {
		n++
	}
	return n, it.Error()
}

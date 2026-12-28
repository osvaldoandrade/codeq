package processors

import (
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/cgroup"
)

// limitOf returns the CPU limit of the container in processors, which can be a part
// of one. It is 0 when there is none, or none that can be read.
func limitOf(files cgroup.Source) float64 {
	var quota, period string
	if both, found, _ := files.V2("cpu.max"); found {
		quota, period, _ = strings.Cut(both, " ")
	} else {
		quota, _, _ = files.V1("cpu", "cpu.cfs_quota_us")
		period, _, _ = files.V1("cpu", "cpu.cfs_period_us")
	}
	// Without a limit the quota is "max", and -1 in v1.
	allowed, err := strconv.Atoi(quota)
	if err != nil || allowed <= 0 {
		return 0
	}
	of, err := strconv.Atoi(period)
	if err != nil || of <= 0 {
		return 0
	}
	return float64(allowed) / float64(of)
}

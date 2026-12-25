package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// version is what the tag of a release says.
type version struct {
	tag     string // vX.Y.Z, or vX.Y.Z-rc.N for a release candidate
	numbers [3]int // X, Y and Z
	final   bool   // it is not a release candidate
}

// tagPattern is the rule of scripts/release/plan.sh and of the Cut Release
// workflow. A number has at most nine digits, so that it fits an int.
var tagPattern = regexp.MustCompile(`^v([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})(-rc\.[0-9]+)?$`)

func parseTag(tag string) (version, bool) {
	parts := tagPattern.FindStringSubmatch(tag)
	if parts == nil {
		return version{}, false
	}
	v := version{tag: tag, final: parts[4] == ""}
	for i := range v.numbers {
		v.numbers[i], _ = strconv.Atoi(parts[i+1]) // the pattern allows digits only
	}
	return v, true
}

// String returns the version without the leading "v" of the tag.
func (v version) String() string { return strings.TrimPrefix(v.tag, "v") }

// above reports whether the numbers of v are higher than those of other.
func (v version) above(other version) bool {
	return slices.Compare(v.numbers[:], other.numbers[:]) > 0
}

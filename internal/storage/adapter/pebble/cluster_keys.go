package pebble

import (
	"bytes"
	"slices"
)

// clusterKeys begin the keys of the replicated state that are about the cluster
// itself: which one it is and which nodes belong to it. A cluster that starts
// from the backup of another one has to do without them, or its nodes would meet
// the old ones again. All other keys belong to the users, and a restore brings
// them back as they were.
var clusterKeys = [][]byte{ClusterKey(), memberKeysStart}

// DescribesCluster reports whether key is about the cluster itself.
func DescribesCluster(key []byte) bool {
	return slices.ContainsFunc(clusterKeys, func(k []byte) bool { return bytes.HasPrefix(key, k) })
}

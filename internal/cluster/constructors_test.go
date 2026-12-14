package cluster

// A ring that cannot be built in a test is a broken fixture, so these helpers
// panic; production code handles the errors NewRing and NewLocalRing return.

func mustRing(nodes []Node) *Ring {
	ring, err := NewRing(nodes)
	if err != nil {
		panic(err)
	}
	return ring
}

func mustLocalRing(ring *Ring, selfID string) *LocalRing {
	local, err := NewLocalRing(ring, selfID)
	if err != nil {
		panic(err)
	}
	return local
}

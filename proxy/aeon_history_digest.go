package proxy

import "crypto/sha256"

// A parked turn needs to compare a replay of the complete history or just its
// last response, not retrieve individual messages. Keep those commitments in
// constant space and extend the full one across successive tool calls.
type aeonHistoryDigest struct {
	count int
	sum   aeonDigest
}

func (d *aeonHistoryDigest) add(item aeonDigest) {
	var pair [2 * sha256.Size]byte
	copy(pair[:sha256.Size], d.sum[:])
	copy(pair[sha256.Size:], item[:])
	d.sum = sha256.Sum256(pair[:])
	d.count++
}

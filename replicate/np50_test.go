package replicate

// NP-50: the full chunks at the front of the replicator's list are
// dropped before each merge scan. They can join no run, so the run the
// scan finds is the same chunks it found with them kept.

import (
	"math/rand/v2"
	"testing"
)

// TestNP50TrimFullPrefix: over random chunk lists, mergeableRun after
// the trim finds the same run (by chunk) as before it, and the trim
// removes exactly the leading full chunks.
func TestNP50TrimFullPrefix(t *testing.T) {
	r := rand.New(rand.NewPCG(50, 50))
	for range 20_000 {
		n := r.IntN(14)
		chunks := make([]shippedChunk, n)
		for i := range chunks {
			chunks[i] = shippedChunk{start: int64(i), end: int64(i + 1), tier: r.IntN(3), full: r.IntN(3) == 0}
		}
		fanIn := 2 + r.IntN(3)
		before := &Replicator{chunks: append([]shippedChunk(nil), chunks...)}
		after := &Replicator{chunks: append([]shippedChunk(nil), chunks...)}
		after.trimFullPrefix()
		lead := 0
		for lead < n && chunks[lead].full {
			lead++
		}
		if len(after.chunks) != n-lead || (len(after.chunks) > 0 && after.chunks[0].full) {
			t.Fatalf("%+v: trimmed to %+v", chunks, after.chunks)
		}
		i, j := before.mergeableRun(fanIn), after.mergeableRun(fanIn)
		if (i < 0) != (j < 0) || (i >= 0 && before.chunks[i] != after.chunks[j]) {
			t.Fatalf("%+v fan-in %d: run at %d before the trim, %d after", chunks, fanIn, i, j)
		}
	}
}

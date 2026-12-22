package service

import (
	"context"
	"time"
)

// VecCacheRoundTrip builds a vec cache from the environment, stores vec under q,
// then reads it back — letting the integration package verify the Redis wiring
// without reaching into unexported fields. Returns (nil,false) when no Redis is
// configured or the round-trip fails.
func VecCacheRoundTrip(ctx context.Context, q string, vec []float32) ([]float32, bool) {
	c := newVecCache("test-model")
	if !c.enabled() {
		return nil, false
	}
	c.set(ctx, q, vec)
	return c.get(ctx, q)
}

// SetEmbedDeadlinesForTest overrides the query-embed deadlines (normally read
// from the environment once at start) and returns a func that restores them.
// warm is the usual wait, cold the wait for the first embed after coldAfter of
// client idleness.
func SetEmbedDeadlinesForTest(warm, cold, coldAfter time.Duration) (restore func()) {
	w, c, a := embedTimeout, embedColdTimeout, embedColdAfter
	embedTimeout, embedColdTimeout, embedColdAfter = warm, cold, coldAfter
	return func() { embedTimeout, embedColdTimeout, embedColdAfter = w, c, a }
}

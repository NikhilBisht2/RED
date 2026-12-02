package store

import (
	"context"
	"time"
)

// ACTIVE EXPIRATION
//
// Lazy expiration (memory.go) only deletes a key when somebody touches it. A
// key that is set once and never read again would stay in memory forever. The
// background loop in this file fixes that. It is the algorithm real Redis uses:
//
//	every 100 ms:
//	    repeat (but never longer than 25 ms in total):
//	        take a random sample of up to 20 keys that HAVE a TTL
//	        delete the ones that have expired
//	        if more than 25% of the sample was expired: go again
//	        otherwise: stop until the next tick
//
// Why this shape?
//   - Sampling instead of scanning keeps each round tiny (the lock is held for
//     at most 20 deletions), so clients are never blocked for long.
//   - The 25% rule is adaptive. If lots of keys expire at once (say, a
//     thousand cache entries created in the same second) the sample is mostly
//     expired, so we keep going and clean up fast. When only a few are left
//     we stop and save CPU.
//   - The 25 ms budget caps the cost at roughly 25% of one CPU even in the
//     worst case.
const (
	// DefaultExpiryInterval is how often the loop wakes up (Redis: 10 times/sec).
	DefaultExpiryInterval = 100 * time.Millisecond

	expiryTimeBudget = 25 * time.Millisecond // max time per wake-up
	expirySampleSize = 20                    // keys examined per round
)

// RunExpiryLoop runs active expiration until ctx is cancelled. It BLOCKS, so
// start it in its own goroutine:
//
//	go store.RunExpiryLoop(ctx, store.DefaultExpiryInterval)
//
// An interval <= 0 falls back to DefaultExpiryInterval (time.NewTicker would
// panic on it).
func (m *Memory) RunExpiryLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultExpiryInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop() // release the ticker's resources when we leave

	for {
		select {
		case <-ctx.Done():
			return // shutdown requested
		case <-ticker.C:
			m.runExpiryBatch()
		}
	}
}

// runExpiryBatch is one wake-up of the loop (the "repeat" part above).
// It is a separate method so tests can call it directly, with no timers.
func (m *Memory) runExpiryBatch() {
	start := time.Now() // the budget is real time, even if the store uses a fake clock

	for time.Since(start) < expiryTimeBudget {
		sampled, expired := m.sampleAndExpire()

		if sampled == 0 {
			return // no key has a TTL, nothing to do
		}
		// Integer form of "expired/sampled <= 25%": stop unless MORE than a
		// quarter of the sample was expired.
		if expired*4 <= sampled {
			return
		}
	}
}

// sampleAndExpire is ONE round: it locks the store, examines up to
// expirySampleSize keys that have a TTL, deletes the expired ones and reports
// how many it looked at and how many it deleted. The lock is released
// between rounds so waiting clients can get in.
func (m *Memory) sampleAndExpire() (sampled, expired int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()

	// Go starts every map iteration at a random position, so breaking out
	// after 20 elements gives a different sample each round. Over many rounds
	// every key gets examined. We only iterate m.expires, so every candidate
	// really has a TTL. The array lives on the stack (no allocation per round).
	var sample [expirySampleSize]string
	for key := range m.expires {
		sample[sampled] = key
		sampled++
		if sampled == expirySampleSize {
			break
		}
	}

	// Delete after the loop above to keep "pick" and "delete" separate. (Go
	// would allow deleting inside the range loop, but this reads clearer.)
	for _, key := range sample[:sampled] {
		if m.isExpiredLocked(key, now) {
			m.removeLocked(key) // from BOTH maps
			expired++
		}
	}
	return sampled, expired
}

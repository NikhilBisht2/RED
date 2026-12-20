package store

import (
	"sync"
	"time"
)

// Memory is the in-memory implementation of Store.
//
// DATA LAYOUT
//
//	data    : key -> Entry        every key lives here
//	expires : key -> expiry time  ONLY keys that have a TTL live here
//
// INVARIANT: every key in `expires` is also in `data`. Every method that
// removes a key must remove it from BOTH maps (use removeLocked), otherwise
// `expires` leaks memory and the expiry loop works on dead keys.
//
// Why a separate `expires` map? The active-expiry loop needs to sample keys
// that HAVE a TTL. If TTLs lived inside `data`, a database with 1,000,000 keys
// and 100 TTLs would force the loop to scan through ~10,000 TTL-less keys
// (under the lock!) to find 1 candidate. With a separate map it samples only
// candidates.
//
// # LOCKING
//
// One sync.Mutex guards both maps. It is a plain Mutex (not RWMutex) because
// EVERY method can delete an expired key, which is a write. Reads that can
// write cannot use a read lock. A later optimisation (do it only after
// benchmarking!) is to let read methods treat expired keys as missing under an
// RLock and leave the deleting to writers and the expiry loop.
//
// Methods whose name ends in "Locked" must only be called with mu held.
type Memory struct {
	mu      sync.Mutex
	data    map[string]Entry
	expires map[string]time.Time
	now     func() time.Time // the clock; replaceable so tests need no Sleep
}

// compile-time proof that *Memory implements Store
var _ Store = (*Memory)(nil)

// NewMemory creates an empty store that uses the real clock.
func NewMemory() *Memory {
	return NewMemoryWithClock(time.Now)
}

// NewMemoryWithClock creates a store with a custom clock. Tests pass a fake
// clock and "advance time" instantly instead of sleeping.
func NewMemoryWithClock(now func() time.Time) *Memory {
	return &Memory{
		data:    make(map[string]Entry),
		expires: make(map[string]time.Time),
		now:     now,
	}
}

// ---------- internal helpers (caller must hold m.mu) ----------

// isExpiredLocked reports whether key has a TTL that has been reached.
// "Reached" means now >= expiry, so a key set to expire at exactly 12:00:00
// is already gone at 12:00:00. It only reads; it deletes nothing.
func (m *Memory) isExpiredLocked(key string, now time.Time) bool {
	exp, hasTTL := m.expires[key]
	return hasTTL && !now.Before(exp)
}

// removeLocked deletes key from both maps (keeps the invariant).
func (m *Memory) removeLocked(key string) {
	delete(m.data, key)
	delete(m.expires, key)
}

// lookupLocked is the core of lazy expiration, used by almost every method:
// it returns the live entry for key, or ok=false if the key is missing. If the
// key exists but has expired, it is deleted on the spot and reported missing.
func (m *Memory) lookupLocked(key string, now time.Time) (Entry, bool) {
	e, ok := m.data[key]
	if !ok {
		return Entry{}, false
	}
	if m.isExpiredLocked(key, now) {
		m.removeLocked(key)
		return Entry{}, false
	}
	return e, true
}

// ---------- Store implementation ----------

func (m *Memory) Get(key string) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lookupLocked(key, m.now())
}

func (m *Memory) Set(key string, e Entry, expiresAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.data[key] = e
	if expiresAt.IsZero() {
		delete(m.expires, key) // plain Set wipes any old TTL
	} else {
		m.expires[key] = expiresAt
	}
}

func (m *Memory) MSet(pairs []Pair) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, p := range pairs {
		m.data[p.Key] = p.Entry
		delete(m.expires, p.Key) // like Set: a plain overwrite clears the TTL
	}
}

func (m *Memory) MGet(keys []string) []Lookup {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now() // one instant for the whole read, so expiry is consistent too
	out := make([]Lookup, len(keys))
	for i, k := range keys {
		out[i].Entry, out[i].OK = m.lookupLocked(k, now)
	}
	return out
}

func (m *Memory) Update(key string, fn UpdateFunc) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// 1. Look at the current state. An expired key counts as missing and has
	//    already been removed (with its TTL) by lookupLocked, so a new value
	//    written below correctly starts with no TTL.
	cur, exists := m.lookupLocked(key, m.now())

	// 2. Let the caller decide, while we still hold the lock: nobody else can
	//    change this key between our read and our write. That is the atomicity.
	next, act, expiresAt, err := fn(cur, exists)
	if err != nil {
		return err // nothing is modified
	}

	// 3. Apply the decision.
	switch act {
	case Write:
		m.data[key] = next // m.expires is untouched, so an existing TTL is preserved
	case WriteTTL:
		m.data[key] = next
		if expiresAt.IsZero() {
			delete(m.expires, key) // zero time = "no TTL": clear any old one
		} else {
			m.expires[key] = expiresAt
		}
	case Remove:
		m.removeLocked(key)
	case NoChange:
	}
	return nil
}

func (m *Memory) Delete(keys ...string) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	deleted := 0
	for _, key := range keys {
		// An expired key is cleaned up by lookupLocked but is not counted:
		// to the client it was already gone. Listing a key twice counts once
		// because the second lookup finds it missing.
		if _, ok := m.lookupLocked(key, now); ok {
			m.removeLocked(key)
			deleted++
		}
	}
	return deleted
}

func (m *Memory) Exists(keys ...string) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	count := 0
	for _, key := range keys {
		if _, ok := m.lookupLocked(key, now); ok {
			count++ // duplicates count every time, like Redis
		}
	}
	return count
}

func (m *Memory) Expire(key string, at time.Time) bool {
	return m.ExpireIf(key, at, 0)
}

func (m *Memory) ExpireIf(key string, at time.Time, cond ExpireCond) bool {
	// A zero time would be interpreted as "expired in year 1" and instantly
	// kill the key (and the zero time also means "no TTL" elsewhere). Reject it.
	if at.IsZero() {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	if _, ok := m.lookupLocked(key, now); !ok {
		return false
	}

	// Conditions are checked against the current TTL, under the same lock that
	// then applies the change, so check and write cannot be separated.
	cur, hasTTL := m.expires[key]
	switch {
	case cond&CondNX != 0 && hasTTL:
		return false
	case cond&CondXX != 0 && !hasTTL:
		return false
	case cond&CondGT != 0 && (!hasTTL || !at.After(cur)):
		return false
	case cond&CondLT != 0 && hasTTL && !at.Before(cur):
		return false
	}

	if !at.After(now) {
		// Expiry in the past or right now: Redis deletes the key immediately
		// and still reports success. We do the same instead of leaving a
		// zombie entry around until someone touches it.
		m.removeLocked(key)
		return true
	}
	m.expires[key] = at
	return true
}

func (m *Memory) Persist(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.lookupLocked(key, m.now()); !ok {
		return false
	}
	if _, hasTTL := m.expires[key]; !hasTTL {
		return false // exists, but there was nothing to remove
	}
	delete(m.expires, key)
	return true
}

func (m *Memory) TTL(key string) (time.Duration, TTLStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	if _, ok := m.lookupLocked(key, now); !ok {
		return 0, TTLNoKey
	}
	exp, hasTTL := m.expires[key]
	if !hasTTL {
		return 0, TTLNoExpiry
	}
	// lookupLocked guarantees now < exp here, so the result is always > 0.
	// (The command layer converts it to whole seconds; Redis rounds to nearest.)
	return exp.Sub(now), TTLHasExpiry
}

func (m *Memory) Keys(pattern string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	matchAll := pattern == "*" // fast path: skip the matcher entirely
	var result []string
	if matchAll {
		result = make([]string, 0, len(m.data))
	} else {
		result = make([]string, 0)
	}

	// Deleting from a map while ranging over it is explicitly allowed in Go.
	for key := range m.data {
		if m.isExpiredLocked(key, now) {
			m.removeLocked(key) // free garbage we happen to walk past
			continue
		}
		if matchAll || Match(pattern, key) {
			result = append(result, key)
		}
	}
	return result
}

func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	// O(1) on purpose. Scanning all keys to purge expired ones (O(N), under
	// the global lock) just to answer a counter query would stall every client.
	// Real Redis behaves the same: DBSIZE includes keys not yet reaped.
	return len(m.data)
}

func (m *Memory) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.data = make(map[string]Entry)
	m.expires = make(map[string]time.Time)
}

func (m *Memory) Range(fn func(key string, e Entry, expiresAt time.Time) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	for key, e := range m.data {
		if m.isExpiredLocked(key, now) {
			m.removeLocked(key)
			continue
		}
		// The map returns the zero time for a missing key, which is exactly
		// the "no expiry" value we promise in the interface.
		if !fn(key, e, m.expires[key]) {
			return
		}
	}
}

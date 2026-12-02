package store

import (
	"errors"
	"time"
)

// This file contains ONLY the contract (types + interface). The actual
// implementation lives in memory.go. Keeping them apart is the whole point of
// having an interface: the command layer depends on Store, never on Memory,
// so the implementation can be swapped (sharded map, LSM-backed, a fake in tests).

// ErrWrongType is returned when a command is used on a key that holds a
// different kind of value. The message is exactly what real Redis sends, so
// the command layer can send it to the client unchanged.
var ErrWrongType = errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")

// TTLStatus explains the result of Store.TTL. The three cases map onto the
// three possible Redis replies: -2 (no key), -1 (no expiry), or seconds left.
type TTLStatus uint8

const (
	TTLNoKey     TTLStatus = iota // key does not exist (Redis replies -2)
	TTLNoExpiry                   // key exists but never expires (Redis replies -1)
	TTLHasExpiry                  // key exists and expires; the duration is meaningful
)

// Action tells Update what to do with the key after your function has run.
type Action uint8

const (
	NoChange Action = iota // leave the key exactly as it was
	Write                  // store the returned Entry and KEEP the key's existing TTL (INCR, APPEND)
	WriteTTL               // store the returned Entry and set the TTL to the returned expiresAt;
	//                        the zero time means "no TTL", so this also CLEARS an old TTL (SET, SETEX)
	Remove // delete the key (and its TTL)
)

// UpdateFunc is an atomic read-modify-write step. Update calls it while the
// store's lock is held:
//
//	cur, exists   the current value; exists is false if the key is missing or already expired
//	next, act     what to do. next is only used for Write and WriteTTL
//	expiresAt     only used for WriteTTL: the new absolute expiry (zero time = no expiry)
//	err           if non-nil nothing is changed and Update returns this error
//
// Why expiresAt exists: "SET key value NX EX 10" must check the condition,
// write the value AND set the TTL as ONE atomic step. Update + a separate
// Expire call would leave a window where other clients see the key without
// its TTL.
//
// RULES: keep it short, and NEVER call the store from inside it (the lock is
// not re-entrant, so that deadlocks).
type UpdateFunc func(cur Entry, exists bool) (next Entry, act Action, expiresAt time.Time, err error)

// Store is the data layer of the database.
//
// Expiry rules shared by every method: a key whose expiry time has passed
// behaves as if it did not exist, even if the background loop has not removed
// it yet ("lazy expiration").
type Store interface {
	// Get returns the entry for key, or ok=false if missing or expired.
	Get(key string) (Entry, bool)

	// Set stores e under key, replacing any previous value of ANY kind.
	// expiresAt is the absolute expiry time; the zero time means "never expires".
	// Any previous TTL is replaced (plain SET clears the TTL in Redis).
	Set(key string, e Entry, expiresAt time.Time)

	// Update runs fn atomically on key. Use it for every read-modify-write
	// command (INCR, APPEND, LPUSH...). Doing Get then Set yourself is a race:
	// two clients can read the same value and one update is lost.
	// Action Write keeps the key's existing TTL (INCR keeps the TTL), while
	// WriteTTL replaces it (SET clears or replaces the TTL).
	Update(key string, fn UpdateFunc) error

	// Delete removes keys and returns how many existed (expired keys don't count).
	Delete(keys ...string) int

	// Exists returns how many of the given keys exist. A key listed twice
	// counts twice, like Redis (EXISTS a a).
	Exists(keys ...string) int

	// Expire sets the absolute expiry time of an existing key. It returns false
	// if the key does not exist, or if at is the zero time (use Persist to
	// remove a TTL). If at is not in the future the key is deleted immediately.
	Expire(key string, at time.Time) bool

	// Persist removes the TTL. It returns true only if the key existed AND had a TTL.
	Persist(key string) bool

	// TTL reports the time left. The duration is only meaningful when the
	// status is TTLHasExpiry; otherwise it is 0 and the status tells the story.
	TTL(key string) (time.Duration, TTLStatus)

	// Keys returns all keys matching the glob pattern (see Match). O(N) and
	// the order is random: sort the result if you need stable output.
	Keys(pattern string) []string

	// Len returns the number of keys, like DBSIZE. O(1). It may include keys
	// that have expired but have not been removed yet (same as real Redis).
	Len() int

	// Clear removes everything (FLUSHALL).
	Clear()

	// Range calls fn for every live key until fn returns false. It runs under
	// the store lock, so fn must be fast and must not call the store. Used for
	// snapshots and AOF rewrite. expiresAt is the zero time for keys without TTL.
	Range(fn func(key string, e Entry, expiresAt time.Time) bool)
}

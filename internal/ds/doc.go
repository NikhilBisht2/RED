// Package ds holds the data structures behind the non-string Redis types:
//
//	List    a doubly linked list          (LPUSH, RPOP, LRANGE ...)
//	Hash    a field -> value map          (HSET, HGET, HGETALL ...)
//	ZSet    a sorted set: a map for O(1) score lookups plus a skip list
//	        for ordered access and ranks  (ZADD, ZRANGE, ZRANK ...)
//
// File layout:
//
//	doc.go       this overview and the shared range helper   (this file)
//	list.go      List
//	hash.go      Hash
//	skiplist.go  the skip list that orders a ZSet (unexported)
//	zset.go      ZSet
//
// # Concurrency
//
// NONE of these types is safe for concurrent use, on purpose. They are stored
// inside the store, and the store's lock is what protects them: every command
// touches them from inside store.Update, which runs while the store's mutex is
// held. Adding a second lock inside each type would only cost time and invite
// lock-ordering bugs.
//
// # Byte slices
//
// Values are []byte. The types never modify a stored slice in place; they
// replace it with a new one. That keeps the rule from store.Entry
// ("treat stored bytes as immutable") true for lists and hashes as well, so a
// snapshot may keep a reference to a value after the lock is released.
package ds

// NormalizeRange converts a Redis style inclusive range into real indexes.
//
// Redis ranges (LRANGE, LTRIM, ZRANGE) are forgiving:
//
//	negative numbers count from the end   -1 is the last element
//	start before the beginning            is treated as 0
//	stop past the end                     is treated as the last element
//	start after stop, or start past end   means "empty"
//
// n is the number of elements. When ok is true, from and to are valid indexes
// with 0 <= from <= to < n. When ok is false the range selects nothing.
//
// Example with n = 5 (elements 0..4):
//
//	NormalizeRange(0, -1, 5)  -> 0, 4, true    (everything)
//	NormalizeRange(-2, -1, 5) -> 3, 4, true    (the last two)
//	NormalizeRange(3, 100, 5) -> 3, 4, true    (stop is clamped)
//	NormalizeRange(4, 1, 5)   -> 0, 0, false   (start after stop)
func NormalizeRange(start, stop, n int) (from, to int, ok bool) {
	if start < 0 {
		start += n
	}
	if stop < 0 {
		stop += n
	}
	if start < 0 {
		start = 0
	}
	if start > stop || start >= n {
		return 0, 0, false
	}
	if stop >= n {
		stop = n - 1
	}
	return start, stop, true
}

package store

import "red/internal/ds"

// Kind says what TYPE of Redis value an Entry holds.
//
// Redis keys are typed: a key holding a string cannot be used with list
// commands (LPUSH on a string key fails with WRONGTYPE). The command layer
// looks at Entry.Kind to detect that.
type Kind uint8

const (
	// iota + 1 on purpose: the zero value of Kind (0) is deliberately NOT a
	// valid kind, so an uninitialised Entry{} can never be mistaken for a string.
	KindString Kind = iota + 1 // iota = 0, so KindString = 1
	KindList   Kind = iota + 1 // iota = 1, so KindList = 2
	KindHash   Kind = iota + 1 // iota = 2, so KindHash = 3
	KindZSet   Kind = iota + 1 // iota = 3, so KindZSet = 4
)

// String returns the name Redis uses in the TYPE command ("string", "list",
// "hash", "zset"). An invalid or zero Kind prints as "none", which is what
// TYPE replies for a missing key.
func (k Kind) String() string {
	switch k {
	case KindString:
		return "string"
	case KindList:
		return "list"
	case KindHash:
		return "hash"
	case KindZSet:
		return "zset"
	default:
		return "none"
	}
}

// Entry is one stored value: its Kind plus the actual data.
//
// Value holds a different Go type depending on Kind:
//
//	KindString -> []byte
//	KindList   -> *ds.List
//	KindHash   -> *ds.Hash
//	KindZSet   -> *ds.ZSet
//
// Always create entries with the New... constructors and read them with the
// typed accessors (Str, List, Hash, ZSet) below, so the Kind and the Go type
// of Value can never disagree.
//
// IMPORTANT RULES
//
//  1. A stored []byte is IMMUTABLE. Entries are handed out by value, but the
//     byte slice inside is shared with the store (copying every value on every
//     Get would be slow). If one goroutine modified those bytes in place while
//     another was writing them to a client, you would have a data race.
//     Commands such as APPEND must therefore build a NEW slice and store that,
//     never modify the old one.
//
//  2. The pointer types (*ds.List, *ds.Hash, *ds.ZSet) are MUTABLE and are NOT
//     safe for concurrent use. Reading or changing them is only allowed while
//     the store lock is held, which means: inside store.Update (even for a
//     read-only command, return NoChange). Never keep one of these pointers
//     after Update returns, and never touch one that came out of Get.
type Entry struct {
	Kind  Kind
	Value any
}

// NewString wraps raw bytes as a string entry. The slice is NOT copied, so the
// caller must not modify it afterwards (see the immutability rule above).
//
// A nil slice is normalised to an empty one so that "empty string" is always a
// real, non-nil value.
func NewString(val []byte) Entry {
	if val == nil {
		val = []byte{}
	}
	return Entry{Kind: KindString, Value: val}
}

// Str returns the bytes of a string entry. ok is false if the entry is not a
// string, which the command layer turns into a WRONGTYPE error.
func (e Entry) Str() (val []byte, ok bool) {
	if e.Kind != KindString {
		return nil, false
	}
	val, ok = e.Value.([]byte)
	return val, ok
}

// NewList wraps a list as an entry. The store takes ownership: the caller must
// not use l afterwards except through the store.
func NewList(l *ds.List) Entry { return Entry{Kind: KindList, Value: l} }

// List returns the list of a list entry. ok is false if the entry is not a
// list (the command layer turns that into WRONGTYPE).
func (e Entry) List() (l *ds.List, ok bool) {
	if e.Kind != KindList {
		return nil, false
	}
	l, ok = e.Value.(*ds.List)
	return l, ok
}

// NewHash wraps a hash as an entry (same ownership rule as NewList).
func NewHash(h *ds.Hash) Entry { return Entry{Kind: KindHash, Value: h} }

// Hash returns the hash of a hash entry. ok is false for any other kind.
func (e Entry) Hash() (h *ds.Hash, ok bool) {
	if e.Kind != KindHash {
		return nil, false
	}
	h, ok = e.Value.(*ds.Hash)
	return h, ok
}

// NewZSet wraps a sorted set as an entry (same ownership rule as NewList).
func NewZSet(z *ds.ZSet) Entry { return Entry{Kind: KindZSet, Value: z} }

// ZSet returns the sorted set of a zset entry. ok is false for any other kind.
func (e Entry) ZSet() (z *ds.ZSet, ok bool) {
	if e.Kind != KindZSet {
		return nil, false
	}
	z, ok = e.Value.(*ds.ZSet)
	return z, ok
}

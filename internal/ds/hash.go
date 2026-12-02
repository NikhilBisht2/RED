package ds

// Hash is the value behind the Redis hash commands: a small map from field
// name to value, stored under ONE key. Think of it as an object or a row:
//
//	HSET user:1 name Nikhil city Amaravati
//
// It is a thin wrapper over a Go map. A wrapper type (instead of using the map
// directly) gives the command layer a small, documented API, a Len method so
// it satisfies the same shape as List and ZSet, and one place to change if the
// representation ever does (Redis itself switches to a compact encoding for
// tiny hashes).
//
// Iteration order of a Go map is random, so Each visits fields in no
// particular order. Callers that need stable output (HGETALL) sort the names.
type Hash struct {
	m map[string][]byte
}

// NewHash returns an empty hash.
func NewHash() *Hash { return &Hash{m: make(map[string][]byte)} }

// Len returns the number of fields.
func (h *Hash) Len() int { return len(h.m) }

// Get returns the value of field. ok is false if the field does not exist.
func (h *Hash) Get(field string) (v []byte, ok bool) {
	v, ok = h.m[field]
	return v, ok
}

// Set stores value under field and reports whether the field is NEW (HSET
// replies with the number of new fields, not the number of writes).
func (h *Hash) Set(field string, value []byte) (isNew bool) {
	_, existed := h.m[field]
	h.m[field] = value
	return !existed
}

// Delete removes field and reports whether it existed.
func (h *Hash) Delete(field string) bool {
	_, existed := h.m[field]
	delete(h.m, field)
	return existed
}

// Each calls fn for every field until fn returns false. fn must not change the
// hash. The order is random.
func (h *Hash) Each(fn func(field string, value []byte) bool) {
	for f, v := range h.m {
		if !fn(f, v) {
			return
		}
	}
}

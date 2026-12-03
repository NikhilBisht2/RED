package store

import (
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- helpers ----------

// fakeClock is a clock tests control by hand. Advance() "waits" instantly, so
// expiry tests are fast and never flaky. It has its own mutex because the
// store may call Now() from the expiry-loop goroutine while a test calls Advance().
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestStore() (*Memory, *fakeClock) {
	c := newFakeClock()
	return NewMemoryWithClock(c.Now), c
}

func val(s string) Entry { return NewString([]byte(s)) }

func mustStr(t *testing.T, e Entry) string {
	t.Helper()
	b, ok := e.Str()
	if !ok {
		t.Fatalf("entry is not a string: %+v", e)
	}
	return string(b)
}

// internalSizes peeks at both maps to verify the invariant "no leaks".
func internalSizes(m *Memory) (data, expires int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.data), len(m.expires)
}

// incr is an UpdateFunc that treats the value as a decimal counter (like INCR).
func incr(cur Entry, exists bool) (Entry, Action, time.Time, error) {
	n := 0
	if exists {
		b, ok := cur.Str()
		if !ok {
			return Entry{}, NoChange, time.Time{}, ErrWrongType
		}
		var err error
		if n, err = strconv.Atoi(string(b)); err != nil {
			return Entry{}, NoChange, time.Time{}, err
		}
	}
	return val(strconv.Itoa(n + 1)), Write, time.Time{}, nil
}

// ---------- entry ----------

func TestEntry(t *testing.T) {
	e := NewString([]byte("hi"))
	if b, ok := e.Str(); !ok || string(b) != "hi" {
		t.Errorf("Str() = %q, %v", b, ok)
	}
	if _, ok := (Entry{Kind: KindList}).Str(); ok {
		t.Error("a list entry must not be readable as a string")
	}
	if b, ok := NewString(nil).Str(); !ok || b == nil {
		t.Error("NewString(nil) must be a non-nil empty string")
	}
	names := map[Kind]string{KindString: "string", KindList: "list", KindHash: "hash", KindZSet: "zset", 0: "none"}
	for k, want := range names {
		if k.String() != want {
			t.Errorf("Kind(%d).String() = %q, want %q", k, k.String(), want)
		}
	}
}

// ---------- basic CRUD ----------

func TestSetGetOverwrite(t *testing.T) {
	m, _ := newTestStore()
	if _, ok := m.Get("missing"); ok {
		t.Fatal("Get on a missing key must report ok=false")
	}
	m.Set("k", val("v1"), time.Time{})
	e, ok := m.Get("k")
	if !ok || mustStr(t, e) != "v1" {
		t.Fatalf("Get = %+v, %v", e, ok)
	}
	m.Set("k", val("v2"), time.Time{})
	e, _ = m.Get("k")
	if mustStr(t, e) != "v2" {
		t.Errorf("overwrite failed: %q", mustStr(t, e))
	}
	// Set replaces a value of ANY kind.
	m.Set("k", Entry{Kind: KindList, Value: nil}, time.Time{})
	if e, _ := m.Get("k"); e.Kind != KindList {
		t.Errorf("kind after overwrite = %v", e.Kind)
	}
}

func TestDeleteAndExistsCounting(t *testing.T) {
	m, _ := newTestStore()
	m.Set("a", val("1"), time.Time{})
	m.Set("b", val("2"), time.Time{})

	if n := m.Exists("a", "a", "zzz"); n != 2 { // duplicates count each time
		t.Errorf("Exists(a, a, zzz) = %d, want 2", n)
	}
	if n := m.Delete("a", "a", "zzz", "b"); n != 2 { // a once, b once
		t.Errorf("Delete = %d, want 2", n)
	}
	if m.Len() != 0 {
		t.Errorf("Len = %d, want 0", m.Len())
	}
}

func TestClearAndLen(t *testing.T) {
	m, clock := newTestStore()
	m.Set("a", val("1"), time.Time{})
	m.Set("b", val("2"), clock.Now().Add(time.Hour))
	if m.Len() != 2 {
		t.Fatalf("Len = %d", m.Len())
	}
	m.Clear()
	if d, e := internalSizes(m); d != 0 || e != 0 {
		t.Errorf("after Clear sizes = %d, %d", d, e)
	}
}

// ---------- TTL ----------

func TestTTLStatuses(t *testing.T) {
	m, clock := newTestStore()

	if d, st := m.TTL("nope"); st != TTLNoKey || d != 0 {
		t.Errorf("missing key: %v %v", d, st)
	}
	m.Set("plain", val("1"), time.Time{})
	if d, st := m.TTL("plain"); st != TTLNoExpiry || d != 0 {
		t.Errorf("no expiry: %v %v", d, st)
	}
	m.Set("temp", val("1"), clock.Now().Add(10*time.Second))
	if d, st := m.TTL("temp"); st != TTLHasExpiry || d != 10*time.Second {
		t.Errorf("fresh TTL: %v %v", d, st)
	}
	clock.Advance(4 * time.Second)
	if d, st := m.TTL("temp"); st != TTLHasExpiry || d != 6*time.Second {
		t.Errorf("after 4s: %v %v", d, st)
	}
}

func TestSetReplacesOldTTL(t *testing.T) {
	m, clock := newTestStore()
	m.Set("k", val("1"), clock.Now().Add(time.Minute))
	m.Set("k", val("2"), time.Time{}) // plain SET clears the TTL
	if _, st := m.TTL("k"); st != TTLNoExpiry {
		t.Errorf("status = %v, want TTLNoExpiry", st)
	}
	if _, e := internalSizes(m); e != 0 {
		t.Errorf("expires map still has %d entries", e)
	}
}

func TestLazyExpiration(t *testing.T) {
	m, clock := newTestStore()
	m.Set("k", val("v"), clock.Now().Add(10*time.Second))

	clock.Advance(9*time.Second + 999*time.Millisecond)
	if _, ok := m.Get("k"); !ok {
		t.Fatal("key must still exist 1ms before expiry")
	}

	clock.Advance(time.Millisecond) // now == expiry time: already expired
	if _, ok := m.Get("k"); ok {
		t.Fatal("key must be gone exactly at its expiry time")
	}
	// Lazy expiry must clean BOTH maps (no leak).
	if d, e := internalSizes(m); d != 0 || e != 0 {
		t.Errorf("leak: data=%d expires=%d", d, e)
	}
}

func TestExpiredKeysAreInvisibleEverywhere(t *testing.T) {
	m, clock := newTestStore()
	m.Set("k", val("v"), clock.Now().Add(time.Second))
	clock.Advance(2 * time.Second)

	if m.Exists("k") != 0 {
		t.Error("Exists counted an expired key")
	}
	if _, st := m.TTL("k"); st != TTLNoKey {
		t.Error("TTL saw an expired key")
	}
	if m.Persist("k") || m.Expire("k", clock.Now().Add(time.Hour)) {
		t.Error("Persist/Expire worked on an expired key")
	}
	if m.Delete("k") != 0 {
		t.Error("Delete counted an expired key")
	}
	if len(m.Keys("*")) != 0 {
		t.Error("Keys returned an expired key")
	}
}

func TestExpireAndPersist(t *testing.T) {
	m, clock := newTestStore()

	if m.Expire("missing", clock.Now().Add(time.Hour)) {
		t.Error("Expire on a missing key must return false")
	}
	m.Set("k", val("v"), time.Time{})
	if m.Persist("k") {
		t.Error("Persist on a key without TTL must return false")
	}
	if !m.Expire("k", clock.Now().Add(5*time.Second)) {
		t.Fatal("Expire on an existing key must return true")
	}
	if d, st := m.TTL("k"); st != TTLHasExpiry || d != 5*time.Second {
		t.Errorf("TTL = %v %v", d, st)
	}
	if !m.Persist("k") {
		t.Fatal("Persist must return true when a TTL existed")
	}
	clock.Advance(time.Hour)
	if _, ok := m.Get("k"); !ok {
		t.Error("a persisted key must survive past its old expiry")
	}
}

func TestExpireInThePastDeletesImmediately(t *testing.T) {
	m, clock := newTestStore()
	m.Set("k", val("v"), time.Time{})
	if !m.Expire("k", clock.Now().Add(-time.Second)) {
		t.Error("Expire should report success like Redis")
	}
	if d, _ := internalSizes(m); d != 0 {
		t.Error("key should be removed immediately, not left as a zombie")
	}
}

func TestExpireRejectsZeroTime(t *testing.T) {
	m, _ := newTestStore()
	m.Set("k", val("v"), time.Time{})
	if m.Expire("k", time.Time{}) {
		t.Error("zero time is not a valid expiry")
	}
	if _, ok := m.Get("k"); !ok {
		t.Error("a rejected Expire must not touch the key")
	}
}

// ---------- Update ----------

func TestUpdateCreateModifyRemove(t *testing.T) {
	m, _ := newTestStore()

	for i := 1; i <= 3; i++ {
		if err := m.Update("n", incr); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := m.Get("n")
	if mustStr(t, e) != "3" {
		t.Errorf("counter = %q, want 3", mustStr(t, e))
	}

	// NoChange leaves the value alone.
	_ = m.Update("n", func(cur Entry, exists bool) (Entry, Action, time.Time, error) {
		return val("zzz"), NoChange, time.Time{}, nil
	})
	if e, _ := m.Get("n"); mustStr(t, e) != "3" {
		t.Error("NoChange modified the value")
	}

	// Remove deletes.
	_ = m.Update("n", func(cur Entry, exists bool) (Entry, Action, time.Time, error) {
		return Entry{}, Remove, time.Time{}, nil
	})
	if _, ok := m.Get("n"); ok {
		t.Error("Remove did not delete the key")
	}
}

func TestUpdateErrorChangesNothing(t *testing.T) {
	m, _ := newTestStore()
	m.Set("l", Entry{Kind: KindList}, time.Time{})

	if err := m.Update("l", incr); !errors.Is(err, ErrWrongType) {
		t.Fatalf("err = %v, want ErrWrongType", err)
	}
	if e, _ := m.Get("l"); e.Kind != KindList {
		t.Error("a failed Update changed the entry")
	}
}

func TestUpdateKeepsTTLButRemoveDropsIt(t *testing.T) {
	m, clock := newTestStore()
	m.Set("n", val("1"), clock.Now().Add(time.Minute))

	_ = m.Update("n", incr)
	if d, st := m.TTL("n"); st != TTLHasExpiry || d != time.Minute {
		t.Errorf("Update must keep the TTL, got %v %v", d, st)
	}

	_ = m.Update("n", func(Entry, bool) (Entry, Action, time.Time, error) {
		return Entry{}, Remove, time.Time{}, nil
	})
	if d, e := internalSizes(m); d != 0 || e != 0 {
		t.Errorf("Remove must clear the TTL too: data=%d expires=%d", d, e)
	}
}

func TestUpdateOnExpiredKeyStartsFresh(t *testing.T) {
	m, clock := newTestStore()
	m.Set("n", val("41"), clock.Now().Add(time.Second))
	clock.Advance(2 * time.Second)

	_ = m.Update("n", incr) // the old "41" is expired, so this creates "1"
	e, _ := m.Get("n")
	if mustStr(t, e) != "1" {
		t.Errorf("got %q, want 1", mustStr(t, e))
	}
	if _, st := m.TTL("n"); st != TTLNoExpiry {
		t.Error("the new value must not inherit the old, expired TTL")
	}
}

// The important test: with Update, concurrent INCRs never lose an update.
// Run with -race. (Try replacing Update by Get+Set and watch the total drop.)
func TestUpdateIsAtomic(t *testing.T) {
	m := NewMemory()
	const workers, perWorker = 100, 1000

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if err := m.Update("counter", incr); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()

	e, _ := m.Get("counter")
	if want := strconv.Itoa(workers * perWorker); mustStr(t, e) != want {
		t.Errorf("counter = %s, want %s (lost updates!)", mustStr(t, e), want)
	}
}

// WriteTTL replaces the TTL atomically together with the value.
func TestUpdateWriteTTL(t *testing.T) {
	m, clock := newTestStore()
	setTTL := func(at time.Time) UpdateFunc {
		return func(Entry, bool) (Entry, Action, time.Time, error) { return val("new"), WriteTTL, at, nil }
	}

	// creates a missing key WITH a TTL, in one step
	if err := m.Update("k", setTTL(clock.Now().Add(10*time.Second))); err != nil {
		t.Fatal(err)
	}
	if d, st := m.TTL("k"); st != TTLHasExpiry || d != 10*time.Second {
		t.Errorf("TTL after create = %v %v", d, st)
	}

	// replaces an existing TTL
	_ = m.Update("k", setTTL(clock.Now().Add(time.Hour)))
	if d, _ := m.TTL("k"); d != time.Hour {
		t.Errorf("TTL after replace = %v", d)
	}

	// the zero time CLEARS the TTL (this is what a plain SET does)
	_ = m.Update("k", setTTL(time.Time{}))
	if _, st := m.TTL("k"); st != TTLNoExpiry {
		t.Errorf("status after clear = %v", st)
	}
	if _, e := internalSizes(m); e != 0 {
		t.Errorf("expires map still has %d entries", e)
	}

	// an error leaves both value and TTL untouched
	m.Set("e", val("keep"), clock.Now().Add(time.Minute))
	boom := errors.New("boom")
	err := m.Update("e", func(Entry, bool) (Entry, Action, time.Time, error) {
		return val("lost"), WriteTTL, time.Time{}, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if e, _ := m.Get("e"); mustStr(t, e) != "keep" {
		t.Error("a failed Update changed the value")
	}
	if d, st := m.TTL("e"); st != TTLHasExpiry || d != time.Minute {
		t.Errorf("a failed Update changed the TTL: %v %v", d, st)
	}
}

// ---------- Keys / Len / Range ----------

func TestKeysPatterns(t *testing.T) {
	m, _ := newTestStore()
	for _, k := range []string{"user:1", "user:2", "user:10", "order:1", ""} {
		m.Set(k, val("x"), time.Time{})
	}

	tests := []struct {
		pattern string
		want    []string
	}{
		{"*", []string{"", "order:1", "user:1", "user:10", "user:2"}},
		{"user:*", []string{"user:1", "user:10", "user:2"}},
		{"user:?", []string{"user:1", "user:2"}},
		{"user:[12]", []string{"user:1", "user:2"}},
		{"*:1", []string{"order:1", "user:1"}},
		{"nomatch*", []string{}},
		{"", []string{""}}, // an empty pattern matches only the empty key, NOT everything
		{"order:1", []string{"order:1"}},
	}
	for _, tc := range tests {
		got := m.Keys(tc.pattern)
		sort.Strings(got)
		if len(got) != len(tc.want) {
			t.Errorf("Keys(%q) = %q, want %q", tc.pattern, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("Keys(%q) = %q, want %q", tc.pattern, got, tc.want)
				break
			}
		}
	}
}

// Len is O(1) and may count expired-but-unreaped keys (like Redis DBSIZE).
func TestLenCountsUnreapedKeys(t *testing.T) {
	m, clock := newTestStore()
	m.Set("k", val("v"), clock.Now().Add(time.Second))
	clock.Advance(2 * time.Second)

	if m.Len() != 1 {
		t.Errorf("Len = %d, an unreaped expired key is still counted", m.Len())
	}
	m.Get("k") // lazy expiry reaps it
	if m.Len() != 0 {
		t.Errorf("Len = %d after reaping, want 0", m.Len())
	}
}

func TestRange(t *testing.T) {
	m, clock := newTestStore()
	m.Set("a", val("1"), time.Time{})
	m.Set("b", val("2"), clock.Now().Add(time.Minute))
	m.Set("gone", val("3"), clock.Now().Add(time.Second))
	clock.Advance(2 * time.Second)

	seen := map[string]time.Time{}
	m.Range(func(key string, e Entry, at time.Time) bool {
		seen[key] = at
		return true
	})
	if len(seen) != 2 {
		t.Fatalf("Range saw %v, want only a and b", seen)
	}
	if !seen["a"].IsZero() {
		t.Error("a has no TTL, expiresAt must be the zero time")
	}
	if !seen["b"].Equal(clock.Now().Add(time.Minute - 2*time.Second)) {
		t.Errorf("b expiresAt = %v", seen["b"])
	}

	count := 0
	m.Range(func(string, Entry, time.Time) bool { count++; return false }) // stop at once
	if count != 1 {
		t.Errorf("Range ignored the early stop: %d calls", count)
	}
}

// ---------- benchmarks ----------

// Raise benchKeys (e.g. to 1_000_000) for the numbers you put in the README.
const benchKeys = 100_000

func benchStore() (*Memory, []string) {
	m := NewMemory()
	keys := make([]string, benchKeys)
	for i := range keys {
		keys[i] = "key:" + strconv.Itoa(i)
		m.Set(keys[i], val("value"), time.Time{})
	}
	return m, keys
}

func BenchmarkGetParallel(b *testing.B) {
	m, keys := benchStore()
	var offset atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(offset.Add(7919)) // each goroutine starts at a different key
		for pb.Next() {
			m.Get(keys[i%benchKeys])
			i++
		}
	})
}

func BenchmarkSetParallel(b *testing.B) {
	m, keys := benchStore()
	e := val("value")
	var offset atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(offset.Add(7919))
		for pb.Next() {
			m.Set(keys[i%benchKeys], e, time.Time{})
			i++
		}
	})
}

// ---------- MSet / MGet / ExpireIf ----------

func TestMSetAndMGet(t *testing.T) {
	clock := newFakeClock()
	m := NewMemoryWithClock(clock.Now)
	m.Set("old", NewString([]byte("x")), clock.Now().Add(time.Minute))

	m.MSet([]Pair{
		{"a", NewString([]byte("1"))},
		{"old", NewString([]byte("y"))}, // overwrite clears the TTL, like Set
		{"a", NewString([]byte("2"))},   // duplicate key: the later pair wins
	})

	got := m.MGet([]string{"a", "missing", "old"})
	if len(got) != 3 {
		t.Fatalf("MGet returned %d results, want 3", len(got))
	}
	if s, _ := got[0].Entry.Str(); !got[0].OK || string(s) != "2" {
		t.Errorf("a = %+v, want 2", got[0])
	}
	if got[1].OK {
		t.Errorf("missing key reported as present: %+v", got[1])
	}
	if _, status := m.TTL("old"); status != TTLNoExpiry {
		t.Errorf("MSet should clear the old TTL, got status %v", status)
	}

	clock.Advance(time.Hour)
	m.Set("short", NewString([]byte("v")), clock.Now().Add(time.Second))
	clock.Advance(2 * time.Second)
	if m.MGet([]string{"short"})[0].OK {
		t.Error("MGet returned an expired key")
	}
}

func TestExpireIfConditions(t *testing.T) {
	clock := newFakeClock()
	m := NewMemoryWithClock(clock.Now)
	at := func(d time.Duration) time.Time { return clock.Now().Add(d) }

	m.Set("k", NewString([]byte("v")), time.Time{})
	cases := []struct {
		name string
		at   time.Duration
		cond ExpireCond
		want bool
	}{
		{"XX on key without ttl", 10 * time.Second, CondXX, false},
		{"GT on key without ttl", 10 * time.Second, CondGT, false},
		{"LT on key without ttl", 10 * time.Second, CondLT, true},
		{"NX on key without ttl", 20 * time.Second, CondNX, false}, // LT above already gave it a TTL
	}
	for _, c := range cases {
		if got := m.ExpireIf("k", at(c.at), c.cond); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	// Now k has a 10s TTL.
	if got := m.ExpireIf("k", at(20*time.Second), CondNX); got {
		t.Error("NX must refuse when a TTL exists")
	}
	if got := m.ExpireIf("k", at(5*time.Second), CondGT); got {
		t.Error("GT must refuse a shorter expiry")
	}
	if got := m.ExpireIf("k", at(30*time.Second), CondGT); !got {
		t.Error("GT must accept a longer expiry")
	}
	if got := m.ExpireIf("k", at(40*time.Second), CondXX|CondLT); got {
		t.Error("XX|LT must refuse a longer expiry")
	}
	if got := m.ExpireIf("k", at(15*time.Second), CondXX|CondLT); !got {
		t.Error("XX|LT must accept a shorter expiry on a key with a TTL")
	}
	if m.ExpireIf("missing", at(time.Second), CondNX) {
		t.Error("ExpireIf on a missing key must be false")
	}
	if m.ExpireIf("k", time.Time{}, 0) {
		t.Error("zero time must be rejected")
	}
}

func TestMSetMGetAreAtomicAtTheStoreLevel(t *testing.T) {
	m := NewMemory()
	m.MSet([]Pair{{"a", NewString([]byte("0"))}, {"b", NewString([]byte("0"))}})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 20000; i++ {
			v := []byte(strconv.Itoa(i))
			m.MSet([]Pair{{"a", NewString(v)}, {"b", NewString(v)}})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20000; i++ {
			r := m.MGet([]string{"a", "b"})
			a, _ := r[0].Entry.Str()
			b, _ := r[1].Entry.Str()
			if string(a) != string(b) {
				t.Errorf("torn read: a=%s b=%s", a, b)
				return
			}
		}
	}()
	wg.Wait()
}

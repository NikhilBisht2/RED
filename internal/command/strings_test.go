package command

import (
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/store"
)

// ---------- GET / SET basics ----------

func TestGetSetBasics(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantNull(t, run(t, r, "GET", "missing"))
	wantOK(t, run(t, r, "SET", "k", "v1"))
	wantBulk(t, run(t, r, "GET", "k"), "v1")
	wantOK(t, run(t, r, "SET", "k", "v2")) // overwrite
	wantBulk(t, run(t, r, "GET", "k"), "v2")
	wantOK(t, run(t, r, "SET", "empty", ""))
	wantBulk(t, run(t, r, "GET", "empty"), "") // an empty string is not null
}

func TestSetOverwritesAnyType(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	putList(st, "l")
	wantOK(t, run(t, r, "SET", "l", "now a string"))
	wantBulk(t, run(t, r, "GET", "l"), "now a string")
}

func TestWrongTypeEverywhere(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	putList(st, "l")
	for _, args := range [][]string{
		{"GET", "l"}, {"STRLEN", "l"}, {"APPEND", "l", "x"},
		{"INCR", "l"}, {"DECR", "l"}, {"INCRBY", "l", "5"}, {"DECRBY", "l", "5"},
		{"SET", "l", "x", "GET"},
	} {
		wantErr(t, run(t, r, args...), "WRONGTYPE")
	}
	// ... but these work on any type
	wantInt(t, run(t, r, "EXISTS", "l"), 1)
	wantReply(t, run(t, r, "TYPE", "l"), resp.SimpleString("list"))
	// MGET gives null for non-strings instead of an error
	wantReply(t, run(t, r, "MGET", "l"), resp.Array(resp.NullBulk()))
	// a failed SET ... GET must not have written anything
	if e, _ := st.Get("l"); e.Kind != store.KindList {
		t.Error("SET ... GET on a list wrote the key")
	}
}

// ---------- SET options ----------

func TestSetNXAndXX(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	wantNull(t, run(t, r, "SET", "k", "v", "XX")) // missing: XX refuses
	wantNull(t, run(t, r, "GET", "k"))
	wantOK(t, run(t, r, "SET", "k", "v", "NX")) // missing: NX allows
	wantNull(t, run(t, r, "SET", "k", "other", "NX"))
	wantBulk(t, run(t, r, "GET", "k"), "v")      // unchanged
	wantOK(t, run(t, r, "SET", "k", "v2", "xx")) // exists: XX allows (lower case)
	wantBulk(t, run(t, r, "GET", "k"), "v2")

	wantErr(t, run(t, r, "SET", "k", "v", "NX", "XX"), "ERR syntax error")
	wantErr(t, run(t, r, "SET", "k", "v", "XX", "NX"), "ERR syntax error")
}

func TestSetGetOption(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	wantNull(t, run(t, r, "SET", "k", "first", "GET")) // no old value
	wantBulk(t, run(t, r, "GET", "k"), "first")        // ... but it was written
	wantBulk(t, run(t, r, "SET", "k", "second", "GET"), "first")
	wantBulk(t, run(t, r, "GET", "k"), "second")

	// GET together with NX: the write is refused but the old value is returned
	wantBulk(t, run(t, r, "SET", "k", "third", "NX", "GET"), "second")
	wantBulk(t, run(t, r, "GET", "k"), "second")
}

func TestSetExpiryOptions(t *testing.T) {
	r, _, clock := newTestRegistry(t)

	wantOK(t, run(t, r, "SET", "a", "v", "EX", "10"))
	wantInt(t, run(t, r, "TTL", "a"), 10)

	wantOK(t, run(t, r, "SET", "b", "v", "px", "2500"))
	wantInt(t, run(t, r, "PTTL", "b"), 2500)

	at := clock.Now().Add(100 * time.Second).Unix()
	wantOK(t, run(t, r, "SET", "c", "v", "EXAT", strconv.FormatInt(at, 10)))
	wantInt(t, run(t, r, "TTL", "c"), 100)

	atMs := clock.Now().Add(5 * time.Second).UnixMilli()
	wantOK(t, run(t, r, "SET", "d", "v", "PXAT", strconv.FormatInt(atMs, 10)))
	wantInt(t, run(t, r, "PTTL", "d"), 5000)

	// the key really disappears when the time is up
	clock.Advance(11 * time.Second)
	wantNull(t, run(t, r, "GET", "a"))
	wantNull(t, run(t, r, "GET", "b"))
	wantBulk(t, run(t, r, "GET", "c"), "v")
}

func TestSetOptionErrors(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"SET", "k", "v", "EX", "0"}, "ERR invalid expire time in 'set' command"},
		{[]string{"SET", "k", "v", "EX", "-5"}, "ERR invalid expire time in 'set' command"},
		{[]string{"SET", "k", "v", "PX", "0"}, "ERR invalid expire time in 'set' command"},
		{[]string{"SET", "k", "v", "EX", "9223372036854775807"}, "ERR invalid expire time in 'set' command"},
		{[]string{"SET", "k", "v", "EX", "abc"}, "ERR value is not an integer"},
		{[]string{"SET", "k", "v", "EX", "1.5"}, "ERR value is not an integer"},
		{[]string{"SET", "k", "v", "EX"}, "ERR syntax error"},
		{[]string{"SET", "k", "v", "EX", "10", "PX", "100"}, "ERR syntax error"},
		{[]string{"SET", "k", "v", "EX", "10", "EX", "20"}, "ERR syntax error"},
		{[]string{"SET", "k", "v", "EX", "10", "KEEPTTL"}, "ERR syntax error"},
		{[]string{"SET", "k", "v", "KEEPTTL", "EX", "10"}, "ERR syntax error"},
		{[]string{"SET", "k", "v", "BOGUS"}, "ERR syntax error"},
		{[]string{"SET", "k", "v", "EX", "10", "BOGUS"}, "ERR syntax error"},
	} {
		wantErr(t, run(t, r, tc.args...), tc.want)
	}
	wantNull(t, run(t, r, "GET", "k")) // none of the failed commands wrote anything
}

func TestPlainSetClearsTTLButKeepTTLKeepsIt(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	run(t, r, "SET", "k", "v", "EX", "100")
	wantInt(t, run(t, r, "TTL", "k"), 100)

	wantOK(t, run(t, r, "SET", "k", "v2", "KEEPTTL"))
	wantInt(t, run(t, r, "TTL", "k"), 100) // kept

	wantOK(t, run(t, r, "SET", "k", "v3"))
	wantInt(t, run(t, r, "TTL", "k"), -1) // plain SET removed it
}

func TestIncrAndAppendKeepTTL(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "SET", "n", "1", "EX", "50")
	run(t, r, "INCR", "n")
	wantInt(t, run(t, r, "TTL", "n"), 50)

	run(t, r, "SET", "s", "a", "EX", "50")
	run(t, r, "APPEND", "s", "b")
	wantInt(t, run(t, r, "TTL", "s"), 50)
}

func TestSetOnExpiredKeyStartsFresh(t *testing.T) {
	r, _, clock := newTestRegistry(t)
	run(t, r, "SET", "k", "old", "EX", "5")
	clock.Advance(6 * time.Second)
	wantOK(t, run(t, r, "SET", "k", "new", "NX")) // the old one is gone, so NX succeeds
	wantInt(t, run(t, r, "TTL", "k"), -1)
}

// ---------- SETNX / SETEX / PSETEX ----------

func TestSetNX(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantInt(t, run(t, r, "SETNX", "k", "a"), 1)
	wantInt(t, run(t, r, "SETNX", "k", "b"), 0)
	wantBulk(t, run(t, r, "GET", "k"), "a")
}

func TestSetEXAndPSetEX(t *testing.T) {
	r, _, clock := newTestRegistry(t)
	wantOK(t, run(t, r, "SETEX", "a", "30", "va"))
	wantInt(t, run(t, r, "TTL", "a"), 30)
	wantBulk(t, run(t, r, "GET", "a"), "va") // note the argument order: key, seconds, value

	wantOK(t, run(t, r, "PSETEX", "b", "1500", "vb"))
	wantInt(t, run(t, r, "PTTL", "b"), 1500)

	wantErr(t, run(t, r, "SETEX", "c", "0", "v"), "ERR invalid expire time in 'setex' command")
	wantErr(t, run(t, r, "SETEX", "c", "-1", "v"), "ERR invalid expire time in 'setex' command")
	wantErr(t, run(t, r, "PSETEX", "c", "0", "v"), "ERR invalid expire time in 'psetex' command")
	wantErr(t, run(t, r, "SETEX", "c", "abc", "v"), "ERR value is not an integer")
	wantNull(t, run(t, r, "GET", "c"))

	clock.Advance(2 * time.Second)
	wantNull(t, run(t, r, "GET", "b"))
	wantBulk(t, run(t, r, "GET", "a"), "va")
}

// ---------- MGET / MSET ----------

func TestMGetAndMSet(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "MSET", "a", "1", "b", "2", "c", "3"))
	wantReply(t, run(t, r, "MGET", "a", "missing", "c", "a"),
		resp.Array(bulk("1"), resp.NullBulk(), bulk("3"), bulk("1")))

	wantErr(t, run(t, r, "MSET", "a", "1", "b"), "ERR wrong number of arguments for 'mset'")
	wantBulk(t, run(t, r, "GET", "a"), "1") // a rejected MSET changes nothing

	run(t, r, "SET", "t", "v", "EX", "10")
	run(t, r, "MSET", "t", "new") // like SET, MSET clears the TTL
	wantInt(t, run(t, r, "TTL", "t"), -1)
}

// ---------- APPEND / STRLEN ----------

func TestAppendAndStrlen(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantInt(t, run(t, r, "STRLEN", "k"), 0)
	wantInt(t, run(t, r, "APPEND", "k", "Hello"), 5) // creates the key
	wantInt(t, run(t, r, "APPEND", "k", " World"), 11)
	wantBulk(t, run(t, r, "GET", "k"), "Hello World")
	wantInt(t, run(t, r, "STRLEN", "k"), 11)
	wantInt(t, run(t, r, "APPEND", "k", ""), 11)
}

// A reader holding the old value must not see it change when APPEND runs.
func TestAppendDoesNotModifyTheOldSlice(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	run(t, r, "SET", "k", "abc")
	e, _ := st.Get("k")
	old, _ := e.Str()

	run(t, r, "APPEND", "k", "def")
	if string(old) != "abc" {
		t.Errorf("the old slice was modified in place: %q", old)
	}
}

// ---------- INCR family ----------

func TestIncrFamily(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantInt(t, run(t, r, "INCR", "n"), 1) // a missing key counts as 0
	wantInt(t, run(t, r, "INCR", "n"), 2)
	wantInt(t, run(t, r, "INCRBY", "n", "10"), 12)
	wantInt(t, run(t, r, "INCRBY", "n", "-20"), -8)
	wantInt(t, run(t, r, "DECR", "n"), -9)
	wantInt(t, run(t, r, "DECRBY", "n", "-19"), 10)
	wantInt(t, run(t, r, "DECRBY", "fresh", "5"), -5)
	wantBulk(t, run(t, r, "GET", "n"), "10") // stored as a plain decimal string
}

func TestIncrOnBadValues(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	for _, v := range []string{"abc", "1.5", "007", "+5", " 5", "", "9223372036854775808"} {
		run(t, r, "SET", "k", v)
		wantErr(t, run(t, r, "INCR", "k"), "ERR value is not an integer or out of range")
		wantBulk(t, run(t, r, "GET", "k"), v) // the value is left untouched
	}
	wantErr(t, run(t, r, "INCRBY", "k", "abc"), "ERR value is not an integer")
	wantErr(t, run(t, r, "DECRBY", "k", "1.5"), "ERR value is not an integer")
}

func TestIncrOverflow(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	max := strconv.FormatInt(math.MaxInt64, 10)
	min := strconv.FormatInt(math.MinInt64, 10)

	run(t, r, "SET", "k", max)
	wantErr(t, run(t, r, "INCR", "k"), "ERR increment or decrement would overflow")
	wantErr(t, run(t, r, "INCRBY", "k", "1"), "ERR increment or decrement would overflow")
	wantBulk(t, run(t, r, "GET", "k"), max)

	run(t, r, "SET", "k", min)
	wantErr(t, run(t, r, "DECR", "k"), "ERR increment or decrement would overflow")
	wantErr(t, run(t, r, "INCRBY", "k", "-1"), "ERR increment or decrement would overflow")
	// negating MinInt64 would wrap around
	wantErr(t, run(t, r, "DECRBY", "k", min), "ERR increment or decrement would overflow")

	run(t, r, "SET", "k", "0")
	wantInt(t, run(t, r, "INCRBY", "k", max), math.MaxInt64) // exactly the maximum is fine

	// The case the DECRBY guard exists for: 0 - MinInt64 = 2^63 does not fit,
	// but the naive "negate the delta, then add" wraps back to MinInt64 and
	// would happily answer with a NEGATIVE number.
	run(t, r, "SET", "z", "0")
	wantErr(t, run(t, r, "DECRBY", "z", min), "ERR increment or decrement would overflow")
	wantBulk(t, run(t, r, "GET", "z"), "0")
}

// The reason Store.Update exists: with -race, 100 goroutines x 1000 INCRs must
// add up to EXACTLY 100000. A Get-then-Set implementation loses updates.
func TestIncrIsAtomic(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	const workers, perWorker = 100, 1000

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				run(t, r, "INCR", "counter")
			}
		}()
	}
	wg.Wait()
	wantBulk(t, run(t, r, "GET", "counter"), fmt.Sprint(workers*perWorker))
}

// SET NX is a lock: when many goroutines race for it, exactly one may win.
func TestSetNXHasExactlyOneWinner(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	const racers = 200
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if run(t, r, "SET", "lock", fmt.Sprint(id), "NX", "EX", "30").Typ == resp.TypeSimpleString {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("%d goroutines got the lock, want exactly 1", winners)
	}
	wantInt(t, run(t, r, "TTL", "lock"), 30) // the winner's TTL was set atomically with the value
}

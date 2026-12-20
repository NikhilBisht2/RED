package command

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/server"
)

// runAsFresh executes a command from a brand new session. Unlike run it does
// not need a *testing.T, so goroutines can use it (t.Fatal must only be called
// from the test's own goroutine).
func runAsFresh(r *Registry, args ...string) resp.Value {
	return runAs(r, &server.Session{ID: 99}, args...)
}

// wantBulks checks that the reply is an array of exactly these bulk strings.
func wantBulks(t *testing.T, got resp.Value, want ...string) {
	t.Helper()
	items := make([]resp.Value, len(want))
	for i, w := range want {
		items[i] = bulk(w)
	}
	wantReply(t, got, resp.Array(items...))
}

func TestListPushOrder(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	// Each LPUSH value goes in FRONT of the previous one: a b c -> c b a.
	wantInt(t, run(t, r, "LPUSH", "k", "a", "b", "c"), 3)
	wantBulks(t, run(t, r, "LRANGE", "k", "0", "-1"), "c", "b", "a")

	// RPUSH appends in argument order.
	wantInt(t, run(t, r, "RPUSH", "k", "x", "y"), 5)
	wantBulks(t, run(t, r, "LRANGE", "k", "0", "-1"), "c", "b", "a", "x", "y")
	wantInt(t, run(t, r, "LLEN", "k"), 5)
	wantInt(t, run(t, r, "LLEN", "missing"), 0)
}

func TestListPop(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantNull(t, run(t, r, "LPOP", "missing"))
	wantNull(t, run(t, r, "RPOP", "missing"))

	run(t, r, "RPUSH", "k", "a", "b", "c", "d")
	wantBulk(t, run(t, r, "LPOP", "k"), "a")
	wantBulk(t, run(t, r, "RPOP", "k"), "d")

	// With a count: an array; asking for more than exists returns what exists.
	run(t, r, "RPUSH", "k", "e", "f")
	wantBulks(t, run(t, r, "LPOP", "k", "2"), "b", "c")
	wantBulks(t, run(t, r, "RPOP", "k", "10"), "f", "e")

	// The list is now empty, so the key is gone (Redis never keeps empty lists).
	wantInt(t, run(t, r, "EXISTS", "k"), 0)
	wantReply(t, run(t, r, "TYPE", "k"), resp.SimpleString("none"))

	// Count form on a missing key is a null array; a zero count on an
	// existing list is an empty array.
	wantReply(t, run(t, r, "LPOP", "missing", "2"), resp.NullArray())
	run(t, r, "RPUSH", "z", "1")
	wantReply(t, run(t, r, "LPOP", "z", "0"), resp.Array())

	wantErr(t, run(t, r, "LPOP", "z", "-1"), "ERR value is out of range")
	wantErr(t, run(t, r, "LPOP", "z", "x"), "ERR value is out of range")
	wantErr(t, run(t, r, "LPOP", "z", "1", "2"), "ERR wrong number of arguments")
}

func TestListRangeIndexSet(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "RPUSH", "k", "a", "b", "c", "d", "e")

	wantBulks(t, run(t, r, "LRANGE", "k", "1", "3"), "b", "c", "d")
	wantBulks(t, run(t, r, "LRANGE", "k", "-2", "-1"), "d", "e")
	wantBulks(t, run(t, r, "LRANGE", "k", "3", "100"), "d", "e")
	wantReply(t, run(t, r, "LRANGE", "k", "4", "1"), resp.Array())
	wantReply(t, run(t, r, "LRANGE", "missing", "0", "-1"), resp.Array())
	wantErr(t, run(t, r, "LRANGE", "k", "a", "1"), "ERR value is not an integer")

	wantBulk(t, run(t, r, "LINDEX", "k", "0"), "a")
	wantBulk(t, run(t, r, "LINDEX", "k", "-1"), "e")
	wantNull(t, run(t, r, "LINDEX", "k", "9"))
	wantNull(t, run(t, r, "LINDEX", "missing", "0"))
	wantErr(t, run(t, r, "LINDEX", "k", "x"), "ERR value is not an integer")

	wantOK(t, run(t, r, "LSET", "k", "1", "B"))
	wantOK(t, run(t, r, "LSET", "k", "-1", "E"))
	wantBulks(t, run(t, r, "LRANGE", "k", "0", "-1"), "a", "B", "c", "d", "E")
	wantErr(t, run(t, r, "LSET", "k", "9", "x"), "ERR index out of range")
	wantErr(t, run(t, r, "LSET", "missing", "0", "x"), "ERR no such key")
	wantInt(t, run(t, r, "EXISTS", "missing"), 0) // a failed LSET must not create the key
}

func TestListTrimAndRem(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	run(t, r, "RPUSH", "k", "a", "b", "c", "d", "e")
	wantOK(t, run(t, r, "LTRIM", "k", "1", "3"))
	wantBulks(t, run(t, r, "LRANGE", "k", "0", "-1"), "b", "c", "d")
	wantOK(t, run(t, r, "LTRIM", "k", "5", "9")) // selects nothing: empties the list
	wantInt(t, run(t, r, "EXISTS", "k"), 0)
	wantOK(t, run(t, r, "LTRIM", "missing", "0", "1"))

	run(t, r, "RPUSH", "k", "a", "b", "a", "c", "a")
	wantInt(t, run(t, r, "LREM", "k", "2", "a"), 2)
	wantBulks(t, run(t, r, "LRANGE", "k", "0", "-1"), "b", "c", "a")
	wantInt(t, run(t, r, "LREM", "k", "-1", "a"), 1)
	wantInt(t, run(t, r, "LREM", "k", "0", "zzz"), 0)
	wantInt(t, run(t, r, "LREM", "k", "0", "b"), 1)
	wantInt(t, run(t, r, "LREM", "k", "0", "c"), 1) // list empties, key vanishes
	wantInt(t, run(t, r, "EXISTS", "k"), 0)
}

func TestListWrongType(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	run(t, r, "SET", "s", "string")
	for _, cmd := range [][]string{
		{"LPUSH", "s", "x"}, {"RPUSH", "s", "x"}, {"LPOP", "s"}, {"LLEN", "s"},
		{"LRANGE", "s", "0", "1"}, {"LINDEX", "s", "0"}, {"LSET", "s", "0", "x"},
		{"LTRIM", "s", "0", "1"}, {"LREM", "s", "0", "x"},
	} {
		wantErr(t, run(t, r, cmd...), "WRONGTYPE")
	}

	run(t, r, "RPUSH", "l", "a")
	wantErr(t, run(t, r, "GET", "l"), "WRONGTYPE")
	wantErr(t, run(t, r, "INCR", "l"), "WRONGTYPE")
	wantErr(t, run(t, r, "HGET", "l", "f"), "WRONGTYPE")
	wantReply(t, run(t, r, "TYPE", "l"), resp.SimpleString("list"))

	// SET replaces a key of any type.
	wantOK(t, run(t, r, "SET", "l", "now a string"))
	wantBulk(t, run(t, r, "GET", "l"), "now a string")
}

func TestListArity(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantErr(t, run(t, r, "LPUSH", "k"), "ERR wrong number of arguments for 'lpush'")
	wantErr(t, run(t, r, "LRANGE", "k", "0"), "ERR wrong number of arguments for 'lrange'")
	wantErr(t, run(t, r, "LLEN"), "ERR wrong number of arguments for 'llen'")
}

// A TTL set on a list must survive pushes and pops, and a NEW list starts
// without one. When the list empties, the key (and so its TTL) is gone.
func TestListTTL(t *testing.T) {
	r, _, clock := newTestRegistry(t)

	run(t, r, "RPUSH", "k", "a")
	wantInt(t, run(t, r, "EXPIRE", "k", "100"), 1)
	run(t, r, "RPUSH", "k", "b")
	run(t, r, "LPOP", "k")
	wantInt(t, run(t, r, "TTL", "k"), 100)

	clock.Advance(101 * time.Second)
	wantInt(t, run(t, r, "LLEN", "k"), 0) // expired
	wantInt(t, run(t, r, "EXISTS", "k"), 0)

	// Emptying a list then pushing again must NOT resurrect the old TTL.
	run(t, r, "RPUSH", "j", "a")
	run(t, r, "EXPIRE", "j", "50")
	run(t, r, "LPOP", "j")
	run(t, r, "RPUSH", "j", "b")
	wantInt(t, run(t, r, "TTL", "j"), -1)
}

// Many clients pushing at once must not lose or duplicate elements. Run with
// -race to also catch unsynchronised access to the list.
func TestListConcurrentPush(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	const workers, each = 8, 200

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				runAsFresh(r, "RPUSH", "k", fmt.Sprintf("%d-%d", w, i))
				runAsFresh(r, "LLEN", "k") // concurrent reads too
			}
		}(w)
	}
	wg.Wait()
	wantInt(t, run(t, r, "LLEN", "k"), workers*each)
}

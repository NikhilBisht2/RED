package command

import (
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"

	"red/internal/resp"
)

func TestHashSetGet(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	// HSET answers with the number of NEW fields.
	wantInt(t, run(t, r, "HSET", "u", "name", "nikhil", "city", "x"), 2)
	wantInt(t, run(t, r, "HSET", "u", "name", "N", "age", "20"), 1) // name overwritten, age new
	wantBulk(t, run(t, r, "HGET", "u", "name"), "N")
	wantNull(t, run(t, r, "HGET", "u", "nope"))
	wantNull(t, run(t, r, "HGET", "missing", "f"))
	wantInt(t, run(t, r, "HLEN", "u"), 3)
	wantInt(t, run(t, r, "HLEN", "missing"), 0)
	wantInt(t, run(t, r, "HEXISTS", "u", "age"), 1)
	wantInt(t, run(t, r, "HEXISTS", "u", "zzz"), 0)
	wantReply(t, run(t, r, "TYPE", "u"), resp.SimpleString("hash"))

	// HSET needs complete field/value pairs.
	wantErr(t, run(t, r, "HSET", "u", "lonely"), "ERR wrong number of arguments for 'hset'")
	wantErr(t, run(t, r, "HSET", "u", "a", "1", "b"), "ERR wrong number of arguments for 'hset'")

	// HMSET is the same with a different reply.
	wantOK(t, run(t, r, "HMSET", "u", "x", "1", "y", "2"))
	wantBulk(t, run(t, r, "HGET", "u", "y"), "2")
}

func TestHashSetNX(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantInt(t, run(t, r, "HSETNX", "u", "f", "first"), 1)
	wantInt(t, run(t, r, "HSETNX", "u", "f", "second"), 0)
	wantBulk(t, run(t, r, "HGET", "u", "f"), "first")
}

func TestHashMultiGetAndEnumerate(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "HSET", "u", "b", "2", "a", "1", "c", "3")

	wantReply(t, run(t, r, "HMGET", "u", "a", "nope", "c"),
		resp.Array(bulk("1"), resp.NullBulk(), bulk("3")))
	// A missing key behaves like a hash with no fields.
	wantReply(t, run(t, r, "HMGET", "missing", "a"), resp.Array(resp.NullBulk()))

	// Output is sorted by field name.
	wantBulks(t, run(t, r, "HGETALL", "u"), "a", "1", "b", "2", "c", "3")
	wantBulks(t, run(t, r, "HKEYS", "u"), "a", "b", "c")
	wantBulks(t, run(t, r, "HVALS", "u"), "1", "2", "3")
	wantReply(t, run(t, r, "HGETALL", "missing"), resp.Array())
}

func TestHashDelete(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "HSET", "u", "a", "1", "b", "2", "c", "3")

	wantInt(t, run(t, r, "HDEL", "u", "a", "zzz"), 1) // only existing fields count
	wantInt(t, run(t, r, "HLEN", "u"), 2)
	wantInt(t, run(t, r, "HDEL", "missing", "a"), 0)

	// Deleting the last field deletes the key.
	wantInt(t, run(t, r, "HDEL", "u", "b", "c"), 2)
	wantInt(t, run(t, r, "EXISTS", "u"), 0)
}

func TestHashIncrBy(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	wantInt(t, run(t, r, "HINCRBY", "h", "n", "5"), 5) // creates key and field
	wantInt(t, run(t, r, "HINCRBY", "h", "n", "-8"), -3)
	wantBulk(t, run(t, r, "HGET", "h", "n"), "-3")

	run(t, r, "HSET", "h", "s", "text")
	wantErr(t, run(t, r, "HINCRBY", "h", "s", "1"), "ERR hash value is not an integer")
	wantErr(t, run(t, r, "HINCRBY", "h", "n", "x"), "ERR value is not an integer")

	run(t, r, "HSET", "h", "big", strconv.FormatInt(math.MaxInt64, 10))
	wantErr(t, run(t, r, "HINCRBY", "h", "big", "1"), "ERR increment or decrement would overflow")
	wantBulk(t, run(t, r, "HGET", "h", "big"), strconv.FormatInt(math.MaxInt64, 10)) // unchanged
}

func TestHashWrongType(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "SET", "s", "x")
	for _, cmd := range [][]string{
		{"HSET", "s", "f", "v"}, {"HGET", "s", "f"}, {"HDEL", "s", "f"}, {"HLEN", "s"},
		{"HGETALL", "s"}, {"HINCRBY", "s", "f", "1"}, {"HEXISTS", "s", "f"},
	} {
		wantErr(t, run(t, r, cmd...), "WRONGTYPE")
	}
	run(t, r, "HSET", "h", "f", "v")
	wantErr(t, run(t, r, "GET", "h"), "WRONGTYPE")
	wantErr(t, run(t, r, "LPUSH", "h", "x"), "WRONGTYPE")
}

func TestHashConcurrentIncr(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	const workers, each = 8, 250
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				runAsFresh(r, "HINCRBY", "h", "n", "1")
				runAsFresh(r, "HSET", "h", fmt.Sprintf("f%d", w), "v")
			}
		}(w)
	}
	wg.Wait()
	// Atomic read-modify-write: no increment may be lost.
	wantBulk(t, run(t, r, "HGET", "h", "n"), strconv.Itoa(workers*each))
	wantInt(t, run(t, r, "HLEN", "h"), workers+1)
}

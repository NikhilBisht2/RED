package command

import (
	"sort"
	"strconv"
	"testing"
	"time"

	"red/internal/resp"
)

func TestDelAndExists(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "MSET", "a", "1", "b", "2", "c", "3")

	wantInt(t, run(t, r, "EXISTS", "a", "b", "zzz"), 2)
	wantInt(t, run(t, r, "EXISTS", "a", "a"), 2) // duplicates count each time
	wantInt(t, run(t, r, "DEL", "a", "zzz"), 1)
	wantInt(t, run(t, r, "DEL", "a"), 0) // already gone
	wantInt(t, run(t, r, "DEL", "b", "c"), 2)
	wantInt(t, run(t, r, "DBSIZE"), 0)
}

func TestDelRemovesAnyType(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	putList(st, "l")
	wantInt(t, run(t, r, "DEL", "l"), 1)
	wantReply(t, run(t, r, "TYPE", "l"), resp.SimpleString("none"))
}

func TestType(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	run(t, r, "SET", "s", "v")
	putList(st, "l")
	wantReply(t, run(t, r, "TYPE", "s"), resp.SimpleString("string"))
	wantReply(t, run(t, r, "TYPE", "l"), resp.SimpleString("list"))
	wantReply(t, run(t, r, "TYPE", "missing"), resp.SimpleString("none"))
}

func TestKeys(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "MSET", "user:1", "a", "user:2", "b", "order:1", "c", "x", "d")

	keys := func(pattern string) []string {
		got := run(t, r, "KEYS", pattern)
		var out []string
		for _, v := range got.Array {
			out = append(out, string(v.Bytes))
		}
		sort.Strings(out)
		return out
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	}
	eq(keys("*"), "order:1", "user:1", "user:2", "x")
	eq(keys("user:*"), "user:1", "user:2")
	eq(keys("user:?"), "user:1", "user:2")
	eq(keys("*:1"), "order:1", "user:1")
	eq(keys("nothing*"))
	wantReply(t, run(t, r, "KEYS", "nothing*"), resp.Array()) // an empty array, not null
}

// ---------- expiry ----------

func TestExpireAndTTL(t *testing.T) {
	r, _, clock := newTestRegistry(t)

	wantInt(t, run(t, r, "TTL", "missing"), -2)
	wantInt(t, run(t, r, "EXPIRE", "missing", "10"), 0)

	run(t, r, "SET", "k", "v")
	wantInt(t, run(t, r, "TTL", "k"), -1)
	wantInt(t, run(t, r, "EXPIRE", "k", "10"), 1)
	wantInt(t, run(t, r, "TTL", "k"), 10)
	wantInt(t, run(t, r, "PTTL", "k"), 10000)

	clock.Advance(4 * time.Second)
	wantInt(t, run(t, r, "TTL", "k"), 6)

	clock.Advance(6 * time.Second) // exactly at the deadline: gone
	wantNull(t, run(t, r, "GET", "k"))
	wantInt(t, run(t, r, "TTL", "k"), -2)
}

func TestTTLRoundsToNearestSecond(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "SET", "k", "v")
	run(t, r, "PEXPIRE", "k", "59900")
	wantInt(t, run(t, r, "TTL", "k"), 60)
	wantInt(t, run(t, r, "PTTL", "k"), 59900)
}

func TestExpireVariants(t *testing.T) {
	r, _, clock := newTestRegistry(t)
	run(t, r, "SET", "a", "v")
	run(t, r, "SET", "b", "v")
	run(t, r, "SET", "c", "v")
	run(t, r, "SET", "d", "v")

	wantInt(t, run(t, r, "PEXPIRE", "a", "2500"), 1)
	wantInt(t, run(t, r, "PTTL", "a"), 2500)

	wantInt(t, run(t, r, "EXPIREAT", "b", strconv.FormatInt(clock.Now().Add(90*time.Second).Unix(), 10)), 1)
	wantInt(t, run(t, r, "TTL", "b"), 90)

	wantInt(t, run(t, r, "PEXPIREAT", "c", strconv.FormatInt(clock.Now().Add(1500*time.Millisecond).UnixMilli(), 10)), 1)
	wantInt(t, run(t, r, "PTTL", "c"), 1500)

	wantInt(t, run(t, r, "expire", "d", "5"), 1)  // lower case
	wantInt(t, run(t, r, "EXPIRE", "d", "50"), 1) // replaces the previous TTL
	wantInt(t, run(t, r, "TTL", "d"), 50)
}

func TestExpireInThePastDeletesTheKey(t *testing.T) {
	r, _, clock := newTestRegistry(t)

	run(t, r, "SET", "a", "v")
	wantInt(t, run(t, r, "EXPIRE", "a", "0"), 1) // reply says success, key is gone
	wantNull(t, run(t, r, "GET", "a"))

	run(t, r, "SET", "b", "v")
	wantInt(t, run(t, r, "EXPIRE", "b", "-10"), 1)
	wantNull(t, run(t, r, "GET", "b"))

	run(t, r, "SET", "c", "v")
	past := strconv.FormatInt(clock.Now().Add(-time.Hour).Unix(), 10)
	wantInt(t, run(t, r, "EXPIREAT", "c", past), 1)
	wantNull(t, run(t, r, "GET", "c"))

	wantInt(t, run(t, r, "EXPIRE", "never-existed", "-5"), 0)
}

func TestExpireErrors(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "SET", "k", "v")
	wantErr(t, run(t, r, "EXPIRE", "k", "abc"), "ERR value is not an integer")
	wantErr(t, run(t, r, "EXPIRE", "k", "1.5"), "ERR value is not an integer")
	wantErr(t, run(t, r, "EXPIRE", "k", "9223372036854775807"), "ERR invalid expire time in 'expire' command")
	wantErr(t, run(t, r, "PEXPIRE", "k", "9223372036854775807"), "ERR invalid expire time in 'pexpire' command")
	wantErr(t, run(t, r, "EXPIREAT", "k", "9223372036854775807"), "ERR invalid expire time in 'expireat' command")
	wantInt(t, run(t, r, "TTL", "k"), -1) // errors did not touch the key
}

func TestPersist(t *testing.T) {
	r, _, clock := newTestRegistry(t)
	wantInt(t, run(t, r, "PERSIST", "missing"), 0)

	run(t, r, "SET", "k", "v")
	wantInt(t, run(t, r, "PERSIST", "k"), 0) // exists, but had no TTL

	run(t, r, "EXPIRE", "k", "10")
	wantInt(t, run(t, r, "PERSIST", "k"), 1)
	wantInt(t, run(t, r, "TTL", "k"), -1)

	clock.Advance(time.Hour)
	wantBulk(t, run(t, r, "GET", "k"), "v") // it survived its old deadline
}

package command

import (
	"math"
	"testing"

	"red/internal/resp"
)

func TestZSetAddAndScore(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	wantInt(t, run(t, r, "ZADD", "z", "1", "a", "2", "b", "3", "c"), 3)
	wantInt(t, run(t, r, "ZADD", "z", "10", "a", "4", "d"), 1) // a updated (not counted), d new
	wantBulk(t, run(t, r, "ZSCORE", "z", "a"), "10")
	wantBulk(t, run(t, r, "ZSCORE", "z", "d"), "4")
	wantNull(t, run(t, r, "ZSCORE", "z", "nope"))
	wantNull(t, run(t, r, "ZSCORE", "missing", "a"))
	wantInt(t, run(t, r, "ZCARD", "z"), 4)
	wantInt(t, run(t, r, "ZCARD", "missing"), 0)
	wantReply(t, run(t, r, "TYPE", "z"), resp.SimpleString("zset"))
}

func TestZSetAddValidation(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	wantErr(t, run(t, r, "ZADD", "z", "abc", "m"), "ERR value is not a valid float")
	wantErr(t, run(t, r, "ZADD", "z", "nan", "m"), "ERR value is not a valid float")
	wantErr(t, run(t, r, "ZADD", "z", "1"), "ERR wrong number of arguments")
	wantErr(t, run(t, r, "ZADD", "z", "1", "a", "2"), "ERR wrong number of arguments")

	// A bad score in the middle must not leave a half-applied update.
	wantErr(t, run(t, r, "ZADD", "z", "1", "a", "bad", "b"), "ERR value is not a valid float")
	wantInt(t, run(t, r, "EXISTS", "z"), 0)
}

func TestZSetScoreFormatting(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "ZADD", "z", "1.5", "a", "-2", "b", "1e3", "c", "inf", "d", "-inf", "e", "0.1", "f")

	for member, want := range map[string]string{
		"a": "1.5", "b": "-2", "c": "1000", "d": "inf", "e": "-inf", "f": "0.1",
	} {
		wantBulk(t, run(t, r, "ZSCORE", "z", member), want)
	}
}

func TestZSetRangeCommands(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "ZADD", "z", "1", "a", "2", "b", "3", "c", "4", "d", "5", "e")

	wantBulks(t, run(t, r, "ZRANGE", "z", "0", "-1"), "a", "b", "c", "d", "e")
	wantBulks(t, run(t, r, "ZRANGE", "z", "1", "2"), "b", "c")
	wantBulks(t, run(t, r, "ZRANGE", "z", "-2", "-1"), "d", "e")
	wantBulks(t, run(t, r, "ZRANGE", "z", "0", "1", "WITHSCORES"), "a", "1", "b", "2")
	wantBulks(t, run(t, r, "ZRANGE", "z", "0", "0", "withscores"), "a", "1")
	wantReply(t, run(t, r, "ZRANGE", "z", "3", "1"), resp.Array())
	wantReply(t, run(t, r, "ZRANGE", "missing", "0", "-1"), resp.Array())
	wantErr(t, run(t, r, "ZRANGE", "z", "0", "1", "BOGUS"), "ERR syntax error")
	wantErr(t, run(t, r, "ZRANGE", "z", "x", "1"), "ERR value is not an integer")

	wantBulks(t, run(t, r, "ZREVRANGE", "z", "0", "1"), "e", "d")
	wantBulks(t, run(t, r, "ZREVRANGE", "z", "0", "-1", "WITHSCORES"), "e", "5", "d", "4", "c", "3", "b", "2", "a", "1")

	wantInt(t, run(t, r, "ZRANK", "z", "a"), 0)
	wantInt(t, run(t, r, "ZRANK", "z", "e"), 4)
	wantNull(t, run(t, r, "ZRANK", "z", "nope"))
	wantNull(t, run(t, r, "ZRANK", "missing", "a"))
}

func TestZSetRangeByScore(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "ZADD", "z", "1", "a", "2", "b", "3", "c", "4", "d", "5", "e")

	wantBulks(t, run(t, r, "ZRANGEBYSCORE", "z", "2", "4"), "b", "c", "d")
	wantBulks(t, run(t, r, "ZRANGEBYSCORE", "z", "(2", "4"), "c", "d")
	wantBulks(t, run(t, r, "ZRANGEBYSCORE", "z", "2", "(4"), "b", "c")
	wantBulks(t, run(t, r, "ZRANGEBYSCORE", "z", "-inf", "+inf"), "a", "b", "c", "d", "e")
	wantBulks(t, run(t, r, "ZRANGEBYSCORE", "z", "4", "5", "WITHSCORES"), "d", "4", "e", "5")
	wantReply(t, run(t, r, "ZRANGEBYSCORE", "z", "10", "20"), resp.Array())
	wantReply(t, run(t, r, "ZRANGEBYSCORE", "missing", "0", "1"), resp.Array())
	wantErr(t, run(t, r, "ZRANGEBYSCORE", "z", "a", "b"), "ERR min or max is not a float")
	wantErr(t, run(t, r, "ZRANGEBYSCORE", "z", "1", "2", "LIMIT", "0", "1"), "ERR syntax error")
}

func TestZSetRemoveAndIncr(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "ZADD", "z", "1", "a", "2", "b")

	wantBulk(t, run(t, r, "ZINCRBY", "z", "2.5", "a"), "3.5")
	wantBulk(t, run(t, r, "ZINCRBY", "z", "1", "new"), "1")   // creates the member
	wantBulk(t, run(t, r, "ZINCRBY", "fresh", "7", "m"), "7") // creates the key
	wantErr(t, run(t, r, "ZINCRBY", "z", "abc", "a"), "ERR value is not a valid float")
	wantBulks(t, run(t, r, "ZRANGE", "z", "0", "-1"), "new", "b", "a")

	// +inf then -inf would be NaN, which is refused and changes nothing.
	run(t, r, "ZADD", "z", "inf", "x")
	wantErr(t, run(t, r, "ZINCRBY", "z", "-inf", "x"), "ERR resulting score is not a number")
	wantBulk(t, run(t, r, "ZSCORE", "z", "x"), "inf")

	wantInt(t, run(t, r, "ZREM", "z", "a", "zzz"), 1)
	wantNull(t, run(t, r, "ZSCORE", "z", "a"))
	wantInt(t, run(t, r, "ZREM", "missing", "a"), 0)

	// Removing the last member removes the key.
	run(t, r, "ZADD", "one", "1", "only")
	wantInt(t, run(t, r, "ZREM", "one", "only"), 1)
	wantInt(t, run(t, r, "EXISTS", "one"), 0)
}

func TestZSetWrongType(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "SET", "s", "x")
	for _, cmd := range [][]string{
		{"ZADD", "s", "1", "a"}, {"ZREM", "s", "a"}, {"ZSCORE", "s", "a"}, {"ZCARD", "s"},
		{"ZRANK", "s", "a"}, {"ZRANGE", "s", "0", "1"}, {"ZINCRBY", "s", "1", "a"},
		{"ZRANGEBYSCORE", "s", "0", "1"},
	} {
		wantErr(t, run(t, r, cmd...), "WRONGTYPE")
	}
	run(t, r, "ZADD", "z", "1", "a")
	wantErr(t, run(t, r, "GET", "z"), "WRONGTYPE")
	wantErr(t, run(t, r, "HSET", "z", "f", "v"), "WRONGTYPE")
}

func TestFormatAndParseScore(t *testing.T) {
	for _, tc := range []struct {
		f    float64
		want string
	}{
		{0, "0"}, {1, "1"}, {-1, "-1"}, {1.5, "1.5"}, {0.1, "0.1"}, {1000000, "1000000"},
		{math.Inf(1), "inf"}, {math.Inf(-1), "-inf"}, {1e20, "1e+20"},
	} {
		if got := string(formatScore(tc.f)); got != tc.want {
			t.Errorf("formatScore(%v) = %q, want %q", tc.f, got, tc.want)
		}
		// Whatever we print must read back as exactly the same number.
		if back, ok := parseScore(formatScore(tc.f)); !ok || back != tc.f {
			t.Errorf("score %v does not round trip: %v, %v", tc.f, back, ok)
		}
	}
	for _, bad := range []string{"", "abc", "nan", "NaN", "1 ", " 1", "1,5"} {
		if _, ok := parseScore([]byte(bad)); ok {
			t.Errorf("parseScore(%q) must fail", bad)
		}
	}
	for in, want := range map[string]float64{"5": 5, "-inf": math.Inf(-1), "+inf": math.Inf(1), "inf": math.Inf(1), "1e2": 100} {
		if got, ok := parseScore([]byte(in)); !ok || got != want {
			t.Errorf("parseScore(%q) = %v,%v; want %v", in, got, ok, want)
		}
	}
}

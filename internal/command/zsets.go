package command

import (
	"math"
	"strconv"

	"red/internal/ds"
	"red/internal/resp"
)

// Sorted set commands. A sorted set holds UNIQUE members, each with a floating
// point SCORE, and keeps them ordered by score (ties by member name). Typical
// uses: leaderboards, priority queues, time-ordered indexes.
//
//	ZADD scores 100 alice 250 bob 175 carol
//	ZRANGE scores 0 -1 WITHSCORES      -> alice 100, carol 175, bob 250
//	ZRANK scores bob                    -> 2
//
// The data lives in ds.ZSet (a map plus a skip list); this file is the Redis
// protocol on top of it.
//
// Not implemented: the ZADD options (NX XX GT LT CH INCR), ZRANGE's BYSCORE /
// BYLEX / REV / LIMIT forms, ZREVRANK, ZCOUNT, ZREMRANGEBY*, the lexicographic
// commands and the set algebra (ZUNIONSTORE ...). ZREVRANGE and ZRANGEBYSCORE
// cover the common cases.

func registerZSetCommands(r *Registry) {
	r.Register(Command{Name: "zadd", Arity: -4, Flags: FlagWrite, Fn: cmdZAdd})
	r.Register(Command{Name: "zrem", Arity: -3, Flags: FlagWrite, Fn: cmdZRem})
	r.Register(Command{Name: "zincrby", Arity: 4, Flags: FlagWrite, Fn: cmdZIncrBy})
	r.Register(Command{Name: "zscore", Arity: 3, Flags: FlagReadOnly, Fn: cmdZScore})
	r.Register(Command{Name: "zcard", Arity: 2, Flags: FlagReadOnly, Fn: cmdZCard})
	r.Register(Command{Name: "zrank", Arity: 3, Flags: FlagReadOnly, Fn: cmdZRank})
	r.Register(Command{Name: "zrange", Arity: -4, Flags: FlagReadOnly, Fn: zrangeCmd("zrange", false)})
	r.Register(Command{Name: "zrevrange", Arity: -4, Flags: FlagReadOnly, Fn: zrangeCmd("zrevrange", true)})
	r.Register(Command{Name: "zrangebyscore", Arity: -4, Flags: FlagReadOnly, Fn: cmdZRangeByScore})
}

// ---------- score helpers ----------

// parseScore reads a score argument. It accepts ordinary decimal numbers,
// exponents (1e3) and the infinities (inf, +inf, -inf). NaN is rejected: it is
// not equal to itself, which would make members impossible to order or find.
func parseScore(b []byte) (float64, bool) {
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

// formatScore renders a score the way clients expect: the SHORTEST text that
// reads back as exactly the same number ("1.5", not "1.5000000000000000"),
// without an exponent for ordinary sizes, and "inf" / "-inf" for infinities.
func formatScore(f float64) []byte {
	switch {
	case math.IsInf(f, 1):
		return []byte("inf")
	case math.IsInf(f, -1):
		return []byte("-inf")
	case math.Abs(f) < 1e17:
		return strconv.AppendFloat(nil, f, 'f', -1, 64)
	default:
		return strconv.AppendFloat(nil, f, 'g', -1, 64)
	}
}

// parseBound reads one end of a ZRANGEBYSCORE range: "5", "(5" (exclusive),
// "-inf" or "+inf".
func parseBound(b []byte) (ds.ScoreBound, bool) {
	exclusive := len(b) > 0 && b[0] == '('
	if exclusive {
		b = b[1:]
	}
	f, ok := parseScore(b)
	return ds.ScoreBound{Value: f, Exclusive: exclusive}, ok
}

// entriesReply builds the reply for the range commands: members only, or
// member,score,member,score ... when withScores is set.
func entriesReply(entries []ds.ZEntry, withScores bool) resp.Value {
	per := 1
	if withScores {
		per = 2
	}
	items := make([]resp.Value, 0, per*len(entries))
	for _, e := range entries {
		items = append(items, resp.Bulk([]byte(e.Member)))
		if withScores {
			items = append(items, resp.Bulk(formatScore(e.Score)))
		}
	}
	return resp.Array(items...)
}

// parseWithScores handles the optional trailing WITHSCORES. Any other extra
// argument is a syntax error.
func parseWithScores(extra [][]byte) (withScores, ok bool) {
	switch {
	case len(extra) == 0:
		return false, true
	case len(extra) == 1 && equalFold(extra[0], "withscores"):
		return true, true
	}
	return false, false
}

// ---------- commands ----------

// ZADD key score member [score member ...] -> how many members were NEW.
// Updating the score of an existing member does not count.
//
// ALL scores are parsed before anything is stored, so a bad score in the middle
// cannot leave the set half updated.
func cmdZAdd(c *Context, args [][]byte) resp.Value {
	if len(args)%2 != 0 {
		return wrongArgs("zadd")
	}
	pairs := (len(args) - 2) / 2
	scores := make([]float64, pairs)
	for i := range scores {
		s, ok := parseScore(args[2+2*i])
		if !ok {
			return errReply(errNotFloat)
		}
		scores[i] = s
	}
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		var added int64
		for i, s := range scores {
			if z.Add(string(args[3+2*i]), s) {
				added++
			}
		}
		return resp.Integer(added)
	})
}

// ZREM key member [member ...] -> how many members were removed.
func cmdZRem(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		var removed int64
		for _, m := range args[2:] {
			if z.Remove(string(m)) {
				removed++
			}
		}
		return resp.Integer(removed)
	})
}

// ZINCRBY key increment member -> the new score. A missing member starts at 0.
func cmdZIncrBy(c *Context, args [][]byte) resp.Value {
	incr, ok := parseScore(args[2])
	if !ok {
		return errReply(errNotFloat)
	}
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		member := string(args[3])
		cur, _ := z.Score(member) // 0 when absent
		next := cur + incr
		if math.IsNaN(next) { // +inf plus -inf
			return errReply(errNaN)
		}
		z.Add(member, next)
		return resp.Bulk(formatScore(next))
	})
}

// ZSCORE key member -> the score as a string, or null.
func cmdZScore(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		if s, ok := z.Score(string(args[2])); ok {
			return resp.Bulk(formatScore(s))
		}
		return replyNull
	})
}

// ZCARD key -> number of members.
func cmdZCard(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		return resp.Integer(int64(z.Len()))
	})
}

// ZRANK key member -> the 0-based position in ascending order, or null.
func cmdZRank(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		if r, ok := z.Rank(string(args[2])); ok {
			return resp.Integer(int64(r))
		}
		return replyNull
	})
}

// zrangeCmd builds ZRANGE and ZREVRANGE (they differ only in direction).
//
//	ZRANGE key start stop [WITHSCORES]
//
// start and stop are POSITIONS, with the same negative-index rules as LRANGE.
func zrangeCmd(name string, reverse bool) Handler {
	return func(c *Context, args [][]byte) resp.Value {
		start, ok1 := parseIndex(args[2])
		stop, ok2 := parseIndex(args[3])
		if !ok1 || !ok2 {
			return errReply(errNotInteger)
		}
		withScores, ok := parseWithScores(args[4:])
		if !ok {
			return errReply(errSyntax)
		}
		return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
			from, to, ok := ds.NormalizeRange(start, stop, z.Len())
			if !ok {
				return replyEmptyArray
			}
			if reverse {
				return entriesReply(z.RevRange(from, to), withScores)
			}
			return entriesReply(z.Range(from, to), withScores)
		})
	}
}

// ZRANGEBYSCORE key min max [WITHSCORES] -> the members whose score is in the
// range, lowest first. A bound starting with "(" is exclusive.
func cmdZRangeByScore(c *Context, args [][]byte) resp.Value {
	min, ok1 := parseBound(args[2])
	max, ok2 := parseBound(args[3])
	if !ok1 || !ok2 {
		return errReply(errMinMaxFloat)
	}
	withScores, ok := parseWithScores(args[4:])
	if !ok {
		return errReply(errSyntax)
	}
	return updateTyped(c.Store, string(args[1]), zsetOps, func(z *ds.ZSet) resp.Value {
		return entriesReply(z.RangeByScore(min, max), withScores)
	})
}

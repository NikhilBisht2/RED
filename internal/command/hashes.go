package command

import (
	"math"
	"sort"
	"strconv"

	"red/internal/ds"
	"red/internal/resp"
)

// Hash commands. A hash stores several named fields under ONE key, like a row
// or an object:
//
//	HSET user:1 name Nikhil city Amaravati
//	HGET user:1 name            -> "Nikhil"
//
// The data lives in ds.Hash; this file is the Redis protocol on top of it.
//
// Ordering: a Go map has no order, and real Redis does not promise one either,
// but programs (and tests) are happier with stable output. HGETALL, HKEYS and
// HVALS therefore return fields sorted by name.

func registerHashCommands(r *Registry) {
	r.Register(Command{Name: "hset", Arity: -4, Flags: FlagWrite, Fn: cmdHSet})
	r.Register(Command{Name: "hmset", Arity: -4, Flags: FlagWrite, Fn: cmdHMSet})
	r.Register(Command{Name: "hsetnx", Arity: 4, Flags: FlagWrite, Fn: cmdHSetNX})
	r.Register(Command{Name: "hget", Arity: 3, Flags: FlagReadOnly, Fn: cmdHGet})
	r.Register(Command{Name: "hmget", Arity: -3, Flags: FlagReadOnly, Fn: cmdHMGet})
	r.Register(Command{Name: "hdel", Arity: -3, Flags: FlagWrite, Fn: cmdHDel})
	r.Register(Command{Name: "hexists", Arity: 3, Flags: FlagReadOnly, Fn: cmdHExists})
	r.Register(Command{Name: "hlen", Arity: 2, Flags: FlagReadOnly, Fn: cmdHLen})
	r.Register(Command{Name: "hgetall", Arity: 2, Flags: FlagReadOnly, Fn: cmdHGetAll})
	r.Register(Command{Name: "hkeys", Arity: 2, Flags: FlagReadOnly, Fn: cmdHKeys})
	r.Register(Command{Name: "hvals", Arity: 2, Flags: FlagReadOnly, Fn: cmdHVals})
	r.Register(Command{Name: "hincrby", Arity: 4, Flags: FlagWrite, Fn: cmdHIncrBy})
}

// hsetPairs sets every field/value pair of args[2:] and returns how many
// fields were NEW. The caller has already checked that the pairs are complete.
func hsetPairs(h *ds.Hash, args [][]byte) int64 {
	var added int64
	for i := 2; i+1 < len(args); i += 2 {
		if h.Set(string(args[i]), args[i+1]) {
			added++
		}
	}
	return added
}

// HSET key field value [field value ...] -> how many fields were created.
// (Overwriting an existing field does not count.)
//
// The arity is -4 ("at least 4"), but the arguments after the key must come in
// pairs, so the total count must be even. Arity cannot express that; we check.
func cmdHSet(c *Context, args [][]byte) resp.Value {
	if len(args)%2 != 0 {
		return wrongArgs("hset")
	}
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		return resp.Integer(hsetPairs(h, args))
	})
}

// HMSET is the old name of HSET with multiple pairs; it answers OK.
func cmdHMSet(c *Context, args [][]byte) resp.Value {
	if len(args)%2 != 0 {
		return wrongArgs("hmset")
	}
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		hsetPairs(h, args)
		return replyOK
	})
}

// HSETNX key field value -> 1 if the field was set, 0 if it already existed.
func cmdHSetNX(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		if _, exists := h.Get(string(args[2])); exists {
			return replyZero
		}
		h.Set(string(args[2]), args[3])
		return replyOne
	})
}

// HGET key field -> the value, or null.
func cmdHGet(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		if v, ok := h.Get(string(args[2])); ok {
			return resp.Bulk(v)
		}
		return replyNull
	})
}

// HMGET key field [field ...] -> one entry per field: the value or null.
func cmdHMGet(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		items := make([]resp.Value, len(args)-2)
		for i, f := range args[2:] {
			items[i] = replyNull
			if v, ok := h.Get(string(f)); ok {
				items[i] = resp.Bulk(v)
			}
		}
		return resp.Array(items...)
	})
}

// HDEL key field [field ...] -> how many fields were removed. Removing the
// last field removes the key.
func cmdHDel(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		var removed int64
		for _, f := range args[2:] {
			if h.Delete(string(f)) {
				removed++
			}
		}
		return resp.Integer(removed)
	})
}

// HEXISTS key field -> 1 or 0.
func cmdHExists(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		if _, ok := h.Get(string(args[2])); ok {
			return replyOne
		}
		return replyZero
	})
}

// HLEN key -> number of fields.
func cmdHLen(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		return resp.Integer(int64(h.Len()))
	})
}

// sortedFields returns the hash's field names in ascending order.
func sortedFields(h *ds.Hash) []string {
	fields := make([]string, 0, h.Len())
	h.Each(func(f string, _ []byte) bool {
		fields = append(fields, f)
		return true
	})
	sort.Strings(fields)
	return fields
}

// HGETALL key -> field1, value1, field2, value2 ... (a flat array).
func cmdHGetAll(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		fields := sortedFields(h)
		items := make([]resp.Value, 0, 2*len(fields))
		for _, f := range fields {
			v, _ := h.Get(f)
			items = append(items, resp.Bulk([]byte(f)), resp.Bulk(v))
		}
		return resp.Array(items...)
	})
}

// HKEYS key -> all field names.
func cmdHKeys(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		fields := sortedFields(h)
		items := make([]resp.Value, len(fields))
		for i, f := range fields {
			items[i] = resp.Bulk([]byte(f))
		}
		return resp.Array(items...)
	})
}

// HVALS key -> all values, in the order of their field names.
func cmdHVals(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		fields := sortedFields(h)
		items := make([]resp.Value, len(fields))
		for i, f := range fields {
			v, _ := h.Get(f)
			items[i] = resp.Bulk(v)
		}
		return resp.Array(items...)
	})
}

// HINCRBY key field delta -> the new value. A missing field counts as 0. It
// fails if the stored value is not an integer or the result would overflow.
// Like INCR, it builds a NEW byte slice instead of editing the old one.
func cmdHIncrBy(c *Context, args [][]byte) resp.Value {
	delta, ok := parseInt(args[3])
	if !ok {
		return errReply(errNotInteger)
	}
	return updateTyped(c.Store, string(args[1]), hashOps, func(h *ds.Hash) resp.Value {
		var n int64
		if cur, exists := h.Get(string(args[2])); exists {
			if n, ok = parseInt(cur); !ok {
				return errReply(errHashNotInt)
			}
		}
		// Check BEFORE adding: signed overflow silently wraps in Go.
		if (delta > 0 && n > math.MaxInt64-delta) || (delta < 0 && n < math.MinInt64-delta) {
			return errReply(errOverflow)
		}
		n += delta
		h.Set(string(args[2]), []byte(strconv.FormatInt(n, 10)))
		return resp.Integer(n)
	})
}

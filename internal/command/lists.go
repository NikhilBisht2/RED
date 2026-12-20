package command

import (
	"red/internal/ds"
	"red/internal/resp"
)

// List commands. A Redis list is an ordered sequence of strings, handy as a
// queue (RPUSH + LPOP), a stack (LPUSH + LPOP), or "the latest N items"
// (LPUSH + LTRIM). The data lives in ds.List; this file is only the Redis
// protocol on top of it.
//
// Not implemented: the blocking pops (BLPOP, BRPOP), LINSERT, LPUSHX/RPUSHX,
// LMOVE and friends. Blocking commands need a way to park a client until
// another client pushes, which is a good exercise for later.

func registerListCommands(r *Registry) {
	r.Register(Command{Name: "lpush", Arity: -3, Flags: FlagWrite, Fn: pushCmd(true)})
	r.Register(Command{Name: "rpush", Arity: -3, Flags: FlagWrite, Fn: pushCmd(false)})
	r.Register(Command{Name: "lpop", Arity: -2, Flags: FlagWrite, Fn: popCmd("lpop", true)})
	r.Register(Command{Name: "rpop", Arity: -2, Flags: FlagWrite, Fn: popCmd("rpop", false)})
	r.Register(Command{Name: "llen", Arity: 2, Flags: FlagReadOnly, Fn: cmdLLen})
	r.Register(Command{Name: "lrange", Arity: 4, Flags: FlagReadOnly, Fn: cmdLRange})
	r.Register(Command{Name: "lindex", Arity: 3, Flags: FlagReadOnly, Fn: cmdLIndex})
	r.Register(Command{Name: "lset", Arity: 4, Flags: FlagWrite, Fn: cmdLSet})
	r.Register(Command{Name: "ltrim", Arity: 4, Flags: FlagWrite, Fn: cmdLTrim})
	r.Register(Command{Name: "lrem", Arity: 4, Flags: FlagWrite, Fn: cmdLRem})
}

// pushCmd builds LPUSH (front=true) and RPUSH (front=false).
//
//	LPUSH key v [v ...]  -> the length of the list after the push
//
// Values are pushed ONE BY ONE, in argument order, so LPUSH k a b c leaves the
// list as c b a: each value goes in front of the previous one.
func pushCmd(front bool) Handler {
	return func(c *Context, args [][]byte) resp.Value {
		return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
			for _, v := range args[2:] {
				if front {
					l.PushFront(v)
				} else {
					l.PushBack(v)
				}
			}
			return resp.Integer(int64(l.Len()))
		})
	}
}

// popCmd builds LPOP and RPOP.
//
//	LPOP key          -> the first element, or null if the list is empty/missing
//	LPOP key count    -> an array of up to count elements, or a null array if
//	                     the key does not exist
func popCmd(name string, front bool) Handler {
	pop := func(l *ds.List) ([]byte, bool) {
		if front {
			return l.PopFront()
		}
		return l.PopBack()
	}
	return func(c *Context, args [][]byte) resp.Value {
		if len(args) > 3 {
			return wrongArgs(name)
		}
		key := string(args[1])

		// Form without a count: a single bulk string.
		if len(args) == 2 {
			return updateTyped(c.Store, key, listOps, func(l *ds.List) resp.Value {
				if v, ok := pop(l); ok {
					return resp.Bulk(v)
				}
				return replyNull
			})
		}

		// Form with a count: an array.
		n, ok := parseInt(args[2])
		if !ok || n < 0 {
			return errReply(errPositive)
		}
		return updateTyped(c.Store, key, listOps, func(l *ds.List) resp.Value {
			if l.Len() == 0 {
				return resp.NullArray() // existing lists are never empty, so: no such key
			}
			var popped [][]byte
			for i := int64(0); i < n; i++ {
				v, ok := pop(l)
				if !ok {
					break
				}
				popped = append(popped, v)
			}
			return bulkArray(popped)
		})
	}
}

// LLEN key -> the length (0 for a missing key).
func cmdLLen(c *Context, args [][]byte) resp.Value {
	return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
		return resp.Integer(int64(l.Len()))
	})
}

// LRANGE key start stop -> the elements from start to stop INCLUSIVE.
// Negative indexes count from the end (-1 is the last element) and out of range
// indexes are clamped, so LRANGE k 0 -1 is the whole list.
func cmdLRange(c *Context, args [][]byte) resp.Value {
	start, ok1 := parseIndex(args[2])
	stop, ok2 := parseIndex(args[3])
	if !ok1 || !ok2 {
		return errReply(errNotInteger)
	}
	return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
		return bulkArray(l.Range(start, stop))
	})
}

// LINDEX key index -> the element at index, or null if out of range.
func cmdLIndex(c *Context, args [][]byte) resp.Value {
	i, ok := parseIndex(args[2])
	if !ok {
		return errReply(errNotInteger)
	}
	return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
		if v, ok := l.Index(i); ok {
			return resp.Bulk(v)
		}
		return replyNull
	})
}

// LSET key index value -> OK. Errors if the key does not exist or the index is
// out of range.
func cmdLSet(c *Context, args [][]byte) resp.Value {
	i, ok := parseIndex(args[2])
	if !ok {
		return errReply(errNotInteger)
	}
	return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
		if l.Len() == 0 {
			return errReply(errNoSuchKey)
		}
		if !l.Set(i, args[3]) {
			return errReply(errIndexRange)
		}
		return replyOK
	})
}

// LTRIM key start stop -> OK. Keeps only the elements in the range. A range
// that selects nothing removes the key.
func cmdLTrim(c *Context, args [][]byte) resp.Value {
	start, ok1 := parseIndex(args[2])
	stop, ok2 := parseIndex(args[3])
	if !ok1 || !ok2 {
		return errReply(errNotInteger)
	}
	return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
		l.Trim(start, stop)
		return replyOK
	})
}

// LREM key count value -> how many elements were removed.
//
//	count > 0  remove up to count matches, from head to tail
//	count < 0  remove up to -count matches, from tail to head
//	count = 0  remove all matches
func cmdLRem(c *Context, args [][]byte) resp.Value {
	count, ok := parseIndex(args[2])
	if !ok {
		return errReply(errNotInteger)
	}
	return updateTyped(c.Store, string(args[1]), listOps, func(l *ds.List) resp.Value {
		return resp.Integer(int64(l.Remove(count, args[3])))
	})
}

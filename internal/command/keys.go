package command

import (
	"errors"
	"time"

	"red/internal/resp"
	"red/internal/store"
)

func registerKeyCommands(r *Registry) {
	r.Register(Command{Name: "del", Arity: -2, Flags: FlagWrite, Fn: cmdDel})
	r.Register(Command{Name: "exists", Arity: -2, Flags: FlagReadOnly, Fn: cmdExists})
	r.Register(Command{Name: "type", Arity: 2, Flags: FlagReadOnly, Fn: cmdType})
	r.Register(Command{Name: "keys", Arity: 2, Flags: FlagReadOnly, Fn: cmdKeys})
	r.Register(Command{Name: "persist", Arity: 2, Flags: FlagWrite, Fn: cmdPersist})

	// One factory, four commands: relative or absolute, seconds or milliseconds.
	r.Register(Command{Name: "expire", Arity: -3, Flags: FlagWrite, Fn: expireCmd("expire", time.Second, false)})
	r.Register(Command{Name: "pexpire", Arity: -3, Flags: FlagWrite, Fn: expireCmd("pexpire", time.Millisecond, false)})
	r.Register(Command{Name: "expireat", Arity: -3, Flags: FlagWrite, Fn: expireCmd("expireat", time.Second, true)})
	r.Register(Command{Name: "pexpireat", Arity: -3, Flags: FlagWrite, Fn: expireCmd("pexpireat", time.Millisecond, true)})

	r.Register(Command{Name: "ttl", Arity: 2, Flags: FlagReadOnly, Fn: ttlCmd(time.Second)})
	r.Register(Command{Name: "pttl", Arity: 2, Flags: FlagReadOnly, Fn: ttlCmd(time.Millisecond)})
}

// DEL key [key ...] -> how many keys existed and were deleted.
// It works on a key of any type.
func cmdDel(c *Context, args [][]byte) resp.Value {
	return resp.Integer(int64(c.Store.Delete(bytesToStrings(args[1:])...)))
}

// EXISTS key [key ...] -> how many of the keys exist. A key given twice counts twice.
func cmdExists(c *Context, args [][]byte) resp.Value {
	return resp.Integer(int64(c.Store.Exists(bytesToStrings(args[1:])...)))
}

// TYPE key -> "string", "list", "hash", "zset" or "none".
// Note that this is a SIMPLE string (+string), not a bulk string.
func cmdType(c *Context, args [][]byte) resp.Value {
	e, ok := c.Store.Get(string(args[1]))
	if !ok {
		return resp.SimpleString("none")
	}
	return resp.SimpleString(e.Kind.String())
}

// KEYS pattern -> every key that matches the glob pattern.
// It scans the whole keyspace (O(N)) while holding the store lock, so it is
// meant for debugging, not for production use on big databases.
func cmdKeys(c *Context, args [][]byte) resp.Value {
	keys := c.Store.Keys(string(args[1]))
	items := make([]resp.Value, len(keys))
	for i, k := range keys {
		items[i] = resp.Bulk([]byte(k))
	}
	return resp.Array(items...)
}

// PERSIST key -> 1 if a TTL was removed, 0 if the key is missing or had no TTL.
func cmdPersist(c *Context, args [][]byte) resp.Value {
	if c.Store.Persist(string(args[1])) {
		return replyOne
	}
	return replyZero
}

// expireCmd builds EXPIRE, PEXPIRE, EXPIREAT and PEXPIREAT. They differ only in
// two ways, which the factory captures:
//
//	unit      is the number in seconds or milliseconds?
//	absolute  is it "in N units from now" or a Unix timestamp?
//
// Reply: 1 if the key exists and the TTL was set, 0 if the key does not exist.
// A time that is not in the future deletes the key straight away and still
// answers 1, exactly like Redis (the store does that inside Expire).
func expireCmd(name string, unit time.Duration, absolute bool) Handler {
	return func(c *Context, args [][]byte) resp.Value {
		n, ok := parseInt(args[2])
		if !ok {
			return errReply(errNotInteger)
		}
		// Options come after the number: [NX | XX | GT | LT]. They are parsed
		// (and rejected if invalid) before anything changes, so a command with
		// a bad option never has a partial effect.
		cond, err := parseExpireOptions(args[3:])
		if err != nil {
			return errReply(err)
		}
		at, ok := resolveExpiry(c.Now(), n, unit, absolute)
		if !ok {
			return errReply(invalidExpire(name))
		}
		if c.Store.ExpireIf(string(args[1]), at, cond) {
			return replyOne
		}
		return replyZero
	}
}

// parseExpireOptions turns the trailing arguments of EXPIRE & co into store
// conditions. It follows Redis 7:
//
//	NX  only if the key has no expiry
//	XX  only if the key has an expiry
//	GT  only if the new expiry is later than the current one
//	LT  only if the new expiry is earlier than the current one
//
// NX cannot be combined with XX, GT or LT, and GT cannot be combined with LT.
// Anything else is an error: an option we do not understand must never be
// silently ignored, or the client believes a condition was enforced when it
// was not.
func parseExpireOptions(opts [][]byte) (store.ExpireCond, error) {
	var cond store.ExpireCond
	for _, o := range opts {
		switch {
		case equalFold(o, "nx"):
			cond |= store.CondNX
		case equalFold(o, "xx"):
			cond |= store.CondXX
		case equalFold(o, "gt"):
			cond |= store.CondGT
		case equalFold(o, "lt"):
			cond |= store.CondLT
		default:
			return 0, errors.New("ERR Unsupported option " + string(o))
		}
	}
	if cond&store.CondNX != 0 && cond&(store.CondXX|store.CondGT|store.CondLT) != 0 {
		return 0, errors.New("ERR NX and XX, GT or LT options at the same time are not compatible")
	}
	if cond&store.CondGT != 0 && cond&store.CondLT != 0 {
		return 0, errors.New("ERR GT and LT options at the same time are not compatible")
	}
	return cond, nil
}

// ttlCmd builds TTL (seconds) and PTTL (milliseconds).
//
//	-2  the key does not exist
//	-1  the key exists but has no expiry
//	>=0 time left, rounded to the nearest unit
func ttlCmd(unit time.Duration) Handler {
	return func(c *Context, args [][]byte) resp.Value {
		d, status := c.Store.TTL(string(args[1]))
		switch status {
		case store.TTLNoKey:
			return resp.Integer(-2)
		case store.TTLNoExpiry:
			return resp.Integer(-1)
		default: // store.TTLHasExpiry
			if unit == time.Second {
				return resp.Integer(ttlSeconds(d))
			}
			return resp.Integer(ttlMillis(d))
		}
	}
}

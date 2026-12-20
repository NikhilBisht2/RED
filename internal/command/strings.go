package command

import (
	"math"
	"strconv"
	"time"

	"red/internal/resp"
	"red/internal/store"
)

// maxStringSize is the largest value a string key may hold (same as Redis).
const maxStringSize = 512 * 1024 * 1024

func registerStringCommands(r *Registry) {
	r.Register(Command{Name: "get", Arity: 2, Flags: FlagReadOnly, Fn: cmdGet})
	r.Register(Command{Name: "set", Arity: -3, Flags: FlagWrite, Fn: cmdSet})
	r.Register(Command{Name: "setnx", Arity: 3, Flags: FlagWrite, Fn: cmdSetNX})
	r.Register(Command{Name: "setex", Arity: 4, Flags: FlagWrite, Fn: setexCmd("setex", time.Second)})
	r.Register(Command{Name: "psetex", Arity: 4, Flags: FlagWrite, Fn: setexCmd("psetex", time.Millisecond)})
	r.Register(Command{Name: "mget", Arity: -2, Flags: FlagReadOnly, Fn: cmdMGet})
	r.Register(Command{Name: "mset", Arity: -3, Flags: FlagWrite, Fn: cmdMSet})
	r.Register(Command{Name: "append", Arity: 3, Flags: FlagWrite, Fn: cmdAppend})
	r.Register(Command{Name: "strlen", Arity: 2, Flags: FlagReadOnly, Fn: cmdStrlen})
	r.Register(Command{Name: "incr", Arity: 2, Flags: FlagWrite, Fn: cmdIncr})
	r.Register(Command{Name: "decr", Arity: 2, Flags: FlagWrite, Fn: cmdDecr})
	r.Register(Command{Name: "incrby", Arity: 3, Flags: FlagWrite, Fn: cmdIncrBy})
	r.Register(Command{Name: "decrby", Arity: 3, Flags: FlagWrite, Fn: cmdDecrBy})
}

// GET key -> the value, or null if the key does not exist.
// A key that holds a non-string (a list, say) gives WRONGTYPE.
//
// This is the basic shape of a read command: Get, handle "missing", check the
// type, build the reply.
func cmdGet(c *Context, args [][]byte) resp.Value {
	e, ok := c.Store.Get(string(args[1]))
	if !ok {
		return replyNull
	}
	b, isString := e.Str()
	if !isString {
		return errReply(store.ErrWrongType)
	}
	return resp.Bulk(b)
}

// ---------- SET and friends ----------

// setOptions is the parsed form of SET's optional arguments.
type setOptions struct {
	nx        bool      // only set if the key does NOT exist
	xx        bool      // only set if the key DOES exist
	get       bool      // reply with the old value instead of OK
	keepTTL   bool      // keep the key's current TTL
	hasExpiry bool      // an EX/PX/EXAT/PXAT option was given
	expireAt  time.Time // absolute expiry; the zero time means "no expiry"
}

// expiryOption recognises EX / PX / EXAT / PXAT and says how to read the number.
func expiryOption(opt []byte) (unit time.Duration, absolute, ok bool) {
	switch {
	case equalFold(opt, "ex"):
		return time.Second, false, true
	case equalFold(opt, "px"):
		return time.Millisecond, false, true
	case equalFold(opt, "exat"):
		return time.Second, true, true
	case equalFold(opt, "pxat"):
		return time.Millisecond, true, true
	}
	return 0, false, false
}

// parseSetOptions parses args[from:] (everything after "SET key value").
//
//	[NX | XX] [GET] [EX s | PX ms | EXAT s | PXAT ms | KEEPTTL]
//
// Rules: NX and XX exclude each other; at most one of the expiry options and
// KEEPTTL may appear; EX/PX/EXAT/PXAT need a positive integer after them.
// Anything else is a syntax error.
func parseSetOptions(now time.Time, args [][]byte, from int) (setOptions, error) {
	var o setOptions
	for i := from; i < len(args); i++ {
		opt := args[i]
		switch {
		case equalFold(opt, "nx"):
			if o.xx {
				return o, errSyntax
			}
			o.nx = true

		case equalFold(opt, "xx"):
			if o.nx {
				return o, errSyntax
			}
			o.xx = true

		case equalFold(opt, "get"):
			o.get = true

		case equalFold(opt, "keepttl"):
			if o.hasExpiry || o.keepTTL {
				return o, errSyntax
			}
			o.keepTTL = true

		default:
			unit, absolute, isExpiry := expiryOption(opt)
			if !isExpiry {
				return o, errSyntax // an option we do not know
			}
			if o.hasExpiry || o.keepTTL {
				return o, errSyntax // only one of EX/PX/EXAT/PXAT/KEEPTTL
			}
			if i+1 >= len(args) {
				return o, errSyntax // the option needs a value
			}
			n, ok := parseInt(args[i+1])
			if !ok {
				return o, errNotInteger
			}
			if n <= 0 {
				return o, invalidExpire("set")
			}
			at, ok := resolveExpiry(now, n, unit, absolute)
			if !ok {
				return o, invalidExpire("set")
			}
			o.hasExpiry, o.expireAt = true, at
			i++ // we consumed the value as well
		}
	}
	return o, nil
}

// setResult reports what doSet saw and did.
type setResult struct {
	old     store.Entry // the value before the call (only meaningful if existed)
	existed bool
	wrote   bool // false when NX/XX blocked the write
}

// doSet is the heart of SET, SETNX, SETEX and PSETEX: one ATOMIC
// check-and-write.
//
// It runs as a single store.Update, so the existence check, the NX/XX
// decision, the new value and the new TTL all happen while the store is locked.
// Nobody can slip in between "does it exist?" and "write it".
func doSet(st store.Store, key string, value []byte, o setOptions) (setResult, error) {
	var res setResult
	err := st.Update(key, func(cur store.Entry, exists bool) (store.Entry, store.Action, time.Time, error) {
		res.old, res.existed = cur, exists

		// SET ... GET returns the old value, which only makes sense for a
		// string. If the old value is something else, fail and write nothing.
		if o.get && exists {
			if _, isString := cur.Str(); !isString {
				return store.Entry{}, store.NoChange, time.Time{}, store.ErrWrongType
			}
		}

		// The NX/XX conditions: not an error, just "nothing done".
		if (o.nx && exists) || (o.xx && !exists) {
			return store.Entry{}, store.NoChange, time.Time{}, nil
		}

		res.wrote = true
		// value is stored WITHOUT copying. That is safe because the resp
		// reader allocates a fresh slice for every argument.
		if o.keepTTL {
			return store.NewString(value), store.Write, time.Time{}, nil // keep the TTL
		}
		// WriteTTL replaces the TTL; a zero expireAt clears it. That is why a
		// plain SET removes an old TTL.
		return store.NewString(value), store.WriteTTL, o.expireAt, nil
	})
	return res, err
}

// SET key value [NX|XX] [GET] [EX s|PX ms|EXAT ts|PXAT ms-ts|KEEPTTL]
//
// Replies:
//
//	OK                      the value was stored
//	null                    NX/XX stopped it (without GET)
//	old value or null       when GET was given, whether or not it wrote
//	WRONGTYPE               GET was given and the old value is not a string
func cmdSet(c *Context, args [][]byte) resp.Value {
	o, err := parseSetOptions(c.Now(), args, 3)
	if err != nil {
		return errReply(err)
	}
	res, err := doSet(c.Store, string(args[1]), args[2], o)
	if err != nil {
		return errReply(err)
	}
	if o.get {
		if !res.existed {
			return replyNull
		}
		old, _ := res.old.Str() // doSet already checked that it is a string
		return resp.Bulk(old)
	}
	if !res.wrote {
		return replyNull
	}
	return replyOK
}

// SETNX key value -> 1 if it was set, 0 if the key already existed.
func cmdSetNX(c *Context, args [][]byte) resp.Value {
	res, err := doSet(c.Store, string(args[1]), args[2], setOptions{nx: true})
	if err != nil {
		return errReply(err)
	}
	if res.wrote {
		return replyOne
	}
	return replyZero
}

// setexCmd builds SETEX and PSETEX, which differ only in the unit.
//
//	SETEX  key seconds      value
//	PSETEX key milliseconds value
//
// It returns a Handler (a function) instead of being one itself: this is a
// "handler factory", a way to write one body and register it twice.
func setexCmd(name string, unit time.Duration) Handler {
	return func(c *Context, args [][]byte) resp.Value {
		n, ok := parseInt(args[2])
		if !ok {
			return errReply(errNotInteger)
		}
		if n <= 0 {
			return errReply(invalidExpire(name))
		}
		at, ok := resolveExpiry(c.Now(), n, unit, false)
		if !ok {
			return errReply(invalidExpire(name))
		}
		_, err := doSet(c.Store, string(args[1]), args[3], setOptions{hasExpiry: true, expireAt: at})
		if err != nil {
			return errReply(err)
		}
		return replyOK
	}
}

// ---------- multi-key commands ----------

// MGET key [key ...] -> an array with one entry per key: the value, or null if
// the key is missing OR holds a non-string (MGET never returns WRONGTYPE).
func cmdMGet(c *Context, args [][]byte) resp.Value {
	// One atomic snapshot of every key (a concurrent MSET is seen entirely or
	// not at all). A key holding a non-string gives null, like Redis.
	found := c.Store.MGet(bytesToStrings(args[1:]))
	items := make([]resp.Value, len(found))
	for i, f := range found {
		items[i] = replyNull
		if f.OK {
			if b, isString := f.Entry.Str(); isString {
				items[i] = resp.Bulk(b)
			}
		}
	}
	return resp.Array(items...)
}

// MSET key value [key value ...]
//
// args holds the name plus pairs, so its length must be odd.
//
// The whole assignment is one Store.MSet call, so it is atomic: no other client
// can see some of the keys updated and the rest not.
func cmdMSet(c *Context, args [][]byte) resp.Value {
	if len(args)%2 == 0 {
		return wrongArgs("mset")
	}
	pairs := make([]store.Pair, 0, len(args)/2)
	for i := 1; i < len(args); i += 2 {
		pairs = append(pairs, store.Pair{Key: string(args[i]), Entry: store.NewString(args[i+1])})
	}
	c.Store.MSet(pairs)
	return replyOK
}

// ---------- APPEND / STRLEN ----------

// APPEND key value -> the new length. Creates the key if missing. Keeps the TTL.
func cmdAppend(c *Context, args [][]byte) resp.Value {
	add := args[2]
	var newLen int
	err := c.Store.Update(string(args[1]), func(cur store.Entry, exists bool) (store.Entry, store.Action, time.Time, error) {
		var old []byte
		if exists {
			b, isString := cur.Str()
			if !isString {
				return store.Entry{}, store.NoChange, time.Time{}, store.ErrWrongType
			}
			old = b
		}
		if len(old)+len(add) > maxStringSize {
			return store.Entry{}, store.NoChange, time.Time{}, errTooBig
		}
		// Build a NEW slice. Stored byte slices are shared with readers (a GET
		// reply may still be being written), so they must never be modified.
		nb := make([]byte, len(old)+len(add))
		copy(nb, old)
		copy(nb[len(old):], add)
		newLen = len(nb)
		return store.NewString(nb), store.Write, time.Time{}, nil
	})
	if err != nil {
		return errReply(err)
	}
	return resp.Integer(int64(newLen))
}

// STRLEN key -> length of the value, 0 if the key is missing.
func cmdStrlen(c *Context, args [][]byte) resp.Value {
	e, ok := c.Store.Get(string(args[1]))
	if !ok {
		return replyZero
	}
	b, isString := e.Str()
	if !isString {
		return errReply(store.ErrWrongType)
	}
	return resp.Integer(int64(len(b)))
}

// ---------- INCR family ----------

// incrBy adds delta to the integer stored at key (a missing key counts as 0)
// and returns the new value. INCR, DECR, INCRBY and DECRBY all use it.
//
// The whole read-parse-add-write runs inside one Update, which is what makes
// 1000 concurrent INCRs add up to exactly 1000.
func incrBy(c *Context, key []byte, delta int64) resp.Value {
	var result int64
	err := c.Store.Update(string(key), func(cur store.Entry, exists bool) (store.Entry, store.Action, time.Time, error) {
		var n int64
		if exists {
			b, isString := cur.Str()
			if !isString {
				return store.Entry{}, store.NoChange, time.Time{}, store.ErrWrongType
			}
			var ok bool
			if n, ok = parseInt(b); !ok {
				return store.Entry{}, store.NoChange, time.Time{}, errNotInteger
			}
		}
		// Check for overflow BEFORE adding: signed overflow wraps around
		// silently in Go instead of failing.
		if (delta > 0 && n > math.MaxInt64-delta) || (delta < 0 && n < math.MinInt64-delta) {
			return store.Entry{}, store.NoChange, time.Time{}, errOverflow
		}
		n += delta
		result = n
		// Write (not WriteTTL): INCR keeps the key's TTL.
		return store.NewString([]byte(strconv.FormatInt(n, 10))), store.Write, time.Time{}, nil
	})
	if err != nil {
		return errReply(err)
	}
	return resp.Integer(result)
}

func cmdIncr(c *Context, args [][]byte) resp.Value { return incrBy(c, args[1], 1) }
func cmdDecr(c *Context, args [][]byte) resp.Value { return incrBy(c, args[1], -1) }

func cmdIncrBy(c *Context, args [][]byte) resp.Value {
	delta, ok := parseInt(args[2])
	if !ok {
		return errReply(errNotInteger)
	}
	return incrBy(c, args[1], delta)
}

func cmdDecrBy(c *Context, args [][]byte) resp.Value {
	delta, ok := parseInt(args[2])
	if !ok {
		return errReply(errNotInteger)
	}
	// -MinInt64 does not fit in an int64 (it would wrap to itself), so it must
	// be rejected before negating.
	if delta == math.MinInt64 {
		return errReply(errOverflow)
	}
	return incrBy(c, args[1], -delta)
}

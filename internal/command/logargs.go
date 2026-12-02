package command

import (
	"strconv"
	"time"
)

// loggableArgs returns the arguments to write to the append-only file for a
// write command that just succeeded.
//
// # Why not simply log what the client typed?
//
// Because some commands mean different things at different times. Take
//
//	SET session abc EX 60
//
// "Expire 60 seconds from NOW". If that text is logged and the server is
// restarted an hour later, replaying it would give the key a brand new 60
// seconds, resurrecting a session that should be long dead. So every RELATIVE
// expiry is rewritten as an ABSOLUTE one, using the very instant the command
// ran (Context.Now, read once per command):
//
//	SET k v EX 10 / PX 10 / EXAT t     ->  SET k v PXAT <unix ms>
//	SETEX k 10 v / PSETEX k 10000 v    ->  SET k v PXAT <unix ms>
//	EXPIRE / PEXPIRE / EXPIREAT k n    ->  PEXPIREAT k <unix ms>
//
// After the rewrite, the deadline stored in the log no longer depends on when
// the log is replayed. (The log also records the time of every command, see
// persistence.AOF.Append, so replay runs on the original timeline and every
// "has it expired yet?" decision comes out as it did the first time. That is why
// the expiry loop never has to log a DEL.)
//
// Everything else (SET without options, INCR, LPUSH, ZADD, DEL, ...) is
// deterministic and is logged exactly as received.
//
// The returned slice is NEW when something changed; the input is never
// modified (the byte slices may still be referenced by the store).
func loggableArgs(args [][]byte, now time.Time) [][]byte {
	switch {
	case equalFold(args[0], "set"):
		return logSet(args, now)
	case equalFold(args[0], "setex"):
		return logSetEx(args, now, time.Second)
	case equalFold(args[0], "psetex"):
		return logSetEx(args, now, time.Millisecond)
	case equalFold(args[0], "expire"):
		return logExpire(args, now, time.Second, false)
	case equalFold(args[0], "pexpire"):
		return logExpire(args, now, time.Millisecond, false)
	case equalFold(args[0], "expireat"):
		return logExpire(args, now, time.Second, true)
	}
	return args
}

// pxat renders an absolute expiry as the unix-millisecond argument PXAT takes.
func pxat(at time.Time) []byte {
	return strconv.AppendInt(nil, at.UnixMilli(), 10)
}

// logSet handles SET key value [NX|XX] [GET] [EX s|PX ms|EXAT s|PXAT ms|KEEPTTL].
// Every option is copied unchanged, except the expiry option which becomes PXAT.
func logSet(args [][]byte, now time.Time) [][]byte {
	out := make([][]byte, 0, len(args)+1)
	out = append(out, args[0], args[1], args[2]) // SET key value
	var deadline []byte
	changed := false

	for i := 3; i < len(args); i++ {
		unit, absolute, isExpiry := time.Duration(0), false, false
		switch {
		case equalFold(args[i], "ex"):
			unit, isExpiry = time.Second, true
		case equalFold(args[i], "px"):
			unit, isExpiry = time.Millisecond, true
		case equalFold(args[i], "exat"):
			unit, absolute, isExpiry = time.Second, true, true
		case equalFold(args[i], "pxat"):
			unit, absolute, isExpiry = time.Millisecond, true, true
		}
		if !isExpiry || i+1 >= len(args) {
			out = append(out, args[i]) // NX, XX, GET, KEEPTTL: keep as is
			continue
		}
		n, ok := parseInt(args[i+1])
		at, ok2 := resolveExpiry(now, n, unit, absolute)
		if !ok || !ok2 {
			return args // cannot happen for a command that succeeded; stay safe
		}
		deadline = pxat(at)
		changed = true
		i++ // also skip the number
	}
	if !changed {
		return args
	}
	return append(out, []byte("PXAT"), deadline)
}

// logSetEx handles SETEX key seconds value and PSETEX key millis value.
func logSetEx(args [][]byte, now time.Time, unit time.Duration) [][]byte {
	n, ok := parseInt(args[2])
	at, ok2 := resolveExpiry(now, n, unit, false)
	if !ok || !ok2 {
		return args
	}
	return [][]byte{[]byte("SET"), args[1], args[3], []byte("PXAT"), pxat(at)}
}

// logExpire handles EXPIRE, PEXPIRE and EXPIREAT. Any extra arguments (such as
// an NX/XX/GT/LT option) are carried over after the new absolute time.
func logExpire(args [][]byte, now time.Time, unit time.Duration, absolute bool) [][]byte {
	n, ok := parseInt(args[2])
	at, ok2 := resolveExpiry(now, n, unit, absolute)
	if !ok || !ok2 {
		return args
	}
	out := make([][]byte, 0, len(args))
	out = append(out, []byte("PEXPIREAT"), args[1], pxat(at))
	return append(out, args[3:]...)
}

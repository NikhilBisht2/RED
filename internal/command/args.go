package command

import (
	"bytes"
	"math"
	"strconv"
	"time"
)

// parseInt parses a command argument as an int64, STRICTLY like Redis.
//
// Redis does not accept everything strconv accepts. These are all "not an
// integer" (so INCR on them fails): "+5", "007", "-0", " 5", "5 ", "".
// The trick that gives exactly that behaviour: parse it, format the number
// back, and require the text to be identical. A number written in any
// non-canonical form fails that comparison.
func parseInt(b []byte) (int64, bool) {
	// The longest valid int64 is "-9223372036854775808": 20 bytes.
	if len(b) == 0 || len(b) > 20 {
		return 0, false
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return 0, false // not a number, or does not fit in an int64
	}
	var tmp [24]byte // stack buffer: formatting back allocates nothing
	if !bytes.Equal(strconv.AppendInt(tmp[:0], n, 10), b) {
		return 0, false // a valid number, but not written canonically
	}
	return n, true
}

// equalFold reports whether b equals s, ignoring ASCII case. s must already be
// lower case. It allocates nothing, unlike strings.EqualFold(string(b), s).
// Command options such as EX / ex / Ex are all legal, so this is used a lot.
func equalFold(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != s[i] {
			return false
		}
	}
	return true
}

// bytesToStrings converts command arguments (keys) into strings, which is the
// key type of the store.
func bytesToStrings(args [][]byte) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = string(a)
	}
	return out
}

// ---------- time helpers ----------

// mulDuration computes n*unit and reports false if the result does not fit in
// a time.Duration. Without this check, EXPIRE key 9223372036854775807 would
// silently wrap around to a negative duration and delete the key.
func mulDuration(n int64, unit time.Duration) (time.Duration, bool) {
	u := int64(unit)
	if n > math.MaxInt64/u || n < math.MinInt64/u {
		return 0, false
	}
	return time.Duration(n * u), true
}

// maxUnixSeconds bounds absolute timestamps (about 34,000 years from 1970).
// time.Unix misbehaves for astronomically large values, so reject them.
const maxUnixSeconds = 1 << 40

// resolveExpiry turns the number from a command into an absolute time.
//
//	relative (EX, PX, EXPIRE, PEXPIRE):    now + n*unit
//	absolute (EXAT, PXAT, EXPIREAT, ...):  the Unix timestamp n, in seconds or milliseconds
//
// unit is time.Second or time.Millisecond. ok is false if the value is out of
// range, which callers report as "invalid expire time".
func resolveExpiry(now time.Time, n int64, unit time.Duration, absolute bool) (time.Time, bool) {
	if !absolute {
		d, ok := mulDuration(n, unit)
		if !ok {
			return time.Time{}, false
		}
		return now.Add(d), true
	}
	if unit == time.Second {
		if n > maxUnixSeconds || n < -maxUnixSeconds {
			return time.Time{}, false
		}
		return time.Unix(n, 0), true
	}
	if n/1000 > maxUnixSeconds || n/1000 < -maxUnixSeconds {
		return time.Time{}, false
	}
	return time.UnixMilli(n), true
}

// ttlSeconds converts a remaining duration into the whole seconds TTL prints.
// Redis rounds to the NEAREST second: (ms + 500) / 1000. Plain truncation would
// make a key with 59.9s left report 59.
func ttlSeconds(d time.Duration) int64 {
	return (d.Milliseconds() + 500) / 1000
}

// ttlMillis is the PTTL equivalent.
func ttlMillis(d time.Duration) int64 {
	return d.Milliseconds()
}

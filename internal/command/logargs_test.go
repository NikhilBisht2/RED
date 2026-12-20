package command

import (
	"reflect"
	"strconv"
	"testing"
	"time"
)

// byteArgs converts strings to the [][]byte a command carries.
func byteArgs(parts ...string) [][]byte {
	out := make([][]byte, len(parts))
	for i, p := range parts {
		out[i] = []byte(p)
	}
	return out
}

// asStrings is the reverse, for readable comparisons.
func asStrings(args [][]byte) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = string(a)
	}
	return out
}

func TestLoggableArgs(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).UnixMilli(), 10) }

	tests := []struct {
		name string
		in   []string
		want []string
	}{
		// Commands without a relative time are logged exactly as received.
		{"plain set", []string{"SET", "k", "v"}, []string{"SET", "k", "v"}},
		{"set nx", []string{"SET", "k", "v", "NX"}, []string{"SET", "k", "v", "NX"}},
		{"set keepttl get", []string{"SET", "k", "v", "KEEPTTL", "GET"}, []string{"SET", "k", "v", "KEEPTTL", "GET"}},
		{"incr", []string{"INCR", "n"}, []string{"INCR", "n"}},
		{"del", []string{"DEL", "a", "b"}, []string{"DEL", "a", "b"}},
		{"lpush", []string{"LPUSH", "l", "x"}, []string{"LPUSH", "l", "x"}},
		{"persist", []string{"PERSIST", "k"}, []string{"PERSIST", "k"}},
		{"pexpireat is already absolute", []string{"PEXPIREAT", "k", "123"}, []string{"PEXPIREAT", "k", "123"}},

		// SET with a relative expiry becomes SET ... PXAT <absolute>.
		{"set ex", []string{"SET", "k", "v", "EX", "10"}, []string{"SET", "k", "v", "PXAT", ms(10 * time.Second)}},
		{"set px", []string{"SET", "k", "v", "PX", "1500"}, []string{"SET", "k", "v", "PXAT", ms(1500 * time.Millisecond)}},
		{"set lower case", []string{"set", "k", "v", "ex", "10"}, []string{"set", "k", "v", "PXAT", ms(10 * time.Second)}},
		{"set exat", []string{"SET", "k", "v", "EXAT", "1800000000"}, []string{"SET", "k", "v", "PXAT", "1800000000000"}},
		{"set pxat", []string{"SET", "k", "v", "PXAT", "1800000000123"}, []string{"SET", "k", "v", "PXAT", "1800000000123"}},
		{"set other options keep their place", []string{"SET", "k", "v", "NX", "EX", "5", "GET"},
			[]string{"SET", "k", "v", "NX", "GET", "PXAT", ms(5 * time.Second)}},

		// SETEX / PSETEX become SET.
		{"setex", []string{"SETEX", "k", "5", "v"}, []string{"SET", "k", "v", "PXAT", ms(5 * time.Second)}},
		{"psetex", []string{"PSETEX", "k", "250", "v"}, []string{"SET", "k", "v", "PXAT", ms(250 * time.Millisecond)}},

		// The EXPIRE family becomes PEXPIREAT.
		{"expire", []string{"EXPIRE", "k", "10"}, []string{"PEXPIREAT", "k", ms(10 * time.Second)}},
		{"pexpire", []string{"PEXPIRE", "k", "2500"}, []string{"PEXPIREAT", "k", ms(2500 * time.Millisecond)}},
		{"expireat", []string{"EXPIREAT", "k", "1800000000"}, []string{"PEXPIREAT", "k", "1800000000000"}},
		{"expire keeps trailing options", []string{"EXPIRE", "k", "10", "NX"}, []string{"PEXPIREAT", "k", ms(10 * time.Second), "NX"}},
		{"negative expire", []string{"EXPIRE", "k", "-5"}, []string{"PEXPIREAT", "k", ms(-5 * time.Second)}},

		// Garbage that somehow got here is passed through untouched.
		{"unparsable ex", []string{"SET", "k", "v", "EX", "abc"}, []string{"SET", "k", "v", "EX", "abc"}},
		{"ex without a value", []string{"SET", "k", "v", "EX"}, []string{"SET", "k", "v", "EX"}},
	}
	for _, tc := range tests {
		in := byteArgs(tc.in...)
		got := asStrings(loggableArgs(in, now))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got  %q\n want %q", tc.name, got, tc.want)
		}
		// The input must never be modified: the store may share its bytes.
		if !reflect.DeepEqual(asStrings(in), tc.in) {
			t.Errorf("%s: loggableArgs modified its input: %q", tc.name, asStrings(in))
		}
	}
}

// The reason the rewrite exists: the logged command must give the same
// deadline no matter WHEN it is replayed.
func TestLoggedExpiryIsAbsolute(t *testing.T) {
	var logged [][]string
	r2, _, _ := newTestRegistry(t, WithWriteHook(func(_ time.Time, a [][]byte) error { logged = append(logged, asStrings(a)); return nil }))

	run(t, r2, "SET", "k", "v", "EX", "100")
	if len(logged) != 1 {
		t.Fatalf("logged %v", logged)
	}

	// Replay it into a fresh store whose clock is 60 seconds LATER.
	r3, _, clock3 := newTestRegistry(t)
	clock3.Advance(60 * time.Second)
	wantOK(t, run(t, r3, logged[0]...))
	// The original deadline was start+100s; 60s have passed: 40s remain, not 100.
	wantInt(t, run(t, r3, "TTL", "k"), 40)

	// And replayed after the deadline, the key is simply gone.
	r4, _, clock4 := newTestRegistry(t)
	clock4.Advance(101 * time.Second)
	run(t, r4, logged[0]...)
	wantInt(t, run(t, r4, "EXISTS", "k"), 0)
}

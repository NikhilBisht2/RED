package command

import (
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/server"
	"red/internal/store"
)

// ---------- test helpers ----------

// fakeClock is a clock tests move by hand. It is shared by the store AND the
// registry: EXPIRE computes absolute times with the registry's clock and the
// store compares them with its own, so the two must agree.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newTestRegistry builds a registry on a store that both use one fake clock.
func newTestRegistry(t *testing.T, opts ...Option) (*Registry, *store.Memory, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	st := store.NewMemoryWithClock(clock.Now)
	opts = append([]Option{WithClock(clock.Now)}, opts...)
	return NewRegistry(st, opts...), st, clock
}

// run executes one command, e.g. run(t, r, "SET", "a", "1").
func run(t *testing.T, r *Registry, args ...string) resp.Value {
	t.Helper()
	return runAs(r, &server.Session{ID: 1}, args...)
}

func runAs(r *Registry, s *server.Session, args ...string) resp.Value {
	bs := make([][]byte, len(args))
	for i, a := range args {
		bs[i] = []byte(a)
	}
	return r.Execute(bs, s)
}

func bulk(s string) resp.Value { return resp.Bulk([]byte(s)) }

func wantReply(t *testing.T, got, want resp.Value) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %s", show(got), show(want))
	}
}

func wantOK(t *testing.T, got resp.Value)           { t.Helper(); wantReply(t, got, resp.SimpleString("OK")) }
func wantNull(t *testing.T, got resp.Value)         { t.Helper(); wantReply(t, got, resp.NullBulk()) }
func wantInt(t *testing.T, got resp.Value, n int64) { t.Helper(); wantReply(t, got, resp.Integer(n)) }
func wantBulk(t *testing.T, got resp.Value, s string) {
	t.Helper()
	wantReply(t, got, bulk(s))
}

// wantErr checks that the reply is an error whose text starts with prefix.
func wantErr(t *testing.T, got resp.Value, prefix string) {
	t.Helper()
	if got.Typ != resp.TypeError || !strings.HasPrefix(string(got.Bytes), prefix) {
		t.Fatalf("got %s, want an error starting with %q", show(got), prefix)
	}
}

// show renders a value for failure messages.
func show(v resp.Value) string {
	switch v.Typ {
	case resp.TypeSimpleString:
		return "+" + string(v.Bytes)
	case resp.TypeError:
		return "-" + string(v.Bytes)
	case resp.TypeInteger:
		return ":" + strconv.FormatInt(v.Num, 10)
	case resp.TypeBulkString:
		if v.IsNull {
			return "(null)"
		}
		return "$" + string(v.Bytes)
	case resp.TypeArray:
		if v.IsNull {
			return "(null array)"
		}
		parts := make([]string, len(v.Array))
		for i, e := range v.Array {
			parts[i] = show(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return "(empty value)"
}

// putList stores a list-kind entry directly, to test WRONGTYPE handling.
func putList(st *store.Memory, key string) {
	st.Set(key, store.Entry{Kind: store.KindList}, time.Time{})
}

// ---------- registry ----------

func TestUnknownCommand(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantErr(t, run(t, r, "NOPE"), "ERR unknown command 'NOPE'")
	wantErr(t, run(t, r, strings.Repeat("x", 500)), "ERR unknown command")
	if got := run(t, r, strings.Repeat("x", 500)); len(got.Bytes) > 200 {
		t.Errorf("the echoed command name was not truncated (%d bytes)", len(got.Bytes))
	}
	wantErr(t, r.Execute(nil, &server.Session{}), "ERR unknown command")
}

func TestCommandNamesAreCaseInsensitive(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "sEt", "k", "v"))
	wantBulk(t, run(t, r, "GeT", "k"), "v")
	wantBulk(t, run(t, r, "get", "k"), "v")
}

// One loop checks the argument count of EVERY registered command.
func TestArityOfEveryCommand(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	checked := 0
	for name, cmd := range r.cmds {
		min := cmd.Arity
		if min < 0 {
			min = -min
		}
		if min <= 1 {
			continue // takes no arguments, so there is nothing to leave out
		}
		args := make([]string, min-1) // one item too few
		args[0] = name
		wantReply(t, run(t, r, args...), wrongArgs(name))
		checked++
	}
	if checked < 15 {
		t.Errorf("only %d commands were checked, something is not registered", checked)
	}
	// exact arity must also reject TOO MANY arguments
	wantErr(t, run(t, r, "GET", "a", "b"), "ERR wrong number of arguments for 'get'")
	wantErr(t, run(t, r, "INCR", "a", "b"), "ERR wrong number of arguments for 'incr'")
}

func TestRegisterPanicsOnMistakes(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	fn := func(*Context, [][]byte) resp.Value { return resp.SimpleString("OK") }
	bad := map[string]Command{
		"duplicate":   {Name: "get", Arity: 2, Fn: fn},
		"empty name":  {Name: "", Arity: 2, Fn: fn},
		"nil handler": {Name: "x", Arity: 2},
		"zero arity":  {Name: "y", Arity: 0, Fn: fn},
		"long name":   {Name: strings.Repeat("z", 64), Arity: 1, Fn: fn},
		"mixed case":  {Name: "GET", Arity: 2, Fn: fn}, // lower-cased, so it collides with "get"
	}
	for name, c := range bad {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: Register should have panicked", name)
				}
			}()
			r.Register(c)
		}()
	}
}

func TestRegistersTheExpectedCommands(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	have := map[string]bool{}
	for _, n := range r.Names() {
		have[n] = true
	}
	for _, n := range strings.Fields(`ping echo quit dbsize flushall flushdb info command config select client
		get set setnx setex psetex mget mset append strlen incr decr incrby decrby
		del exists type keys persist expire pexpire expireat pexpireat ttl pttl`) {
		if !have[n] {
			t.Errorf("command %q is not registered", n)
		}
	}
}

func TestWriteHookSeesOnlySuccessfulWrites(t *testing.T) {
	var logged []string
	r, _, _ := newTestRegistry(t, WithWriteHook(func(_ time.Time, args [][]byte) error {
		logged = append(logged, string(args[0]))
		return nil
	}))

	wantOK(t, run(t, r, "SET", "n", "1")) // write, ok      -> logged
	run(t, r, "GET", "n")                 // read            -> not logged
	run(t, r, "INCR", "n")                // write, ok       -> logged
	run(t, r, "SET", "n", "v", "BOGUS")   // write, error    -> not logged
	wantOK(t, run(t, r, "SET", "s", "abc"))
	wantErr(t, run(t, r, "INCR", "s"), "ERR value is not an integer") // write, error -> not logged
	run(t, r, "PING")                                                 // not a write

	want := []string{"SET", "INCR", "SET"}
	if !reflect.DeepEqual(logged, want) {
		t.Errorf("logged %v, want %v", logged, want)
	}
}

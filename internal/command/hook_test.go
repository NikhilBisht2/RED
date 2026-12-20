package command

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/store"
)

// recorder collects what the write hook is given, safely across goroutines.
type recorder struct {
	mu   sync.Mutex
	logs [][]string
}

func (r *recorder) hook(_ time.Time, args [][]byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, asStrings(args))
	return nil
}

func (r *recorder) all() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.logs...)
}

func TestWriteHookReceivesOnlySuccessfulWrites(t *testing.T) {
	rec := &recorder{}
	r, _, _ := newTestRegistry(t, WithWriteHook(rec.hook))

	run(t, r, "SET", "text", "abc")       // logged
	run(t, r, "GET", "text")              // read: not logged
	run(t, r, "INCR", "text")             // fails: not logged
	run(t, r, "LPUSH", "text", "x")       // WRONGTYPE: not logged
	run(t, r, "RPUSH", "l", "a", "b")     // logged
	run(t, r, "HSET", "h", "f", "v")      // logged
	run(t, r, "ZADD", "z", "1", "m")      // logged
	run(t, r, "PUBLISH", "ch", "msg")     // not a data change: not logged
	run(t, r, "PING")                     // not logged
	run(t, r, "NOSUCHCOMMAND")            // not logged
	run(t, r, "SET", "k", "v", "EX", "5") // logged, rewritten to an absolute time

	got := rec.all()
	if len(got) != 5 {
		t.Fatalf("logged %d commands: %v", len(got), got)
	}
	want := [][]string{
		{"SET", "text", "abc"},
		{"RPUSH", "l", "a", "b"},
		{"HSET", "h", "f", "v"},
		{"ZADD", "z", "1", "m"},
	}
	if !reflect.DeepEqual(got[:4], want) {
		t.Errorf("logged %v\nwant   %v", got[:4], want)
	}
	last := got[4]
	if len(last) != 5 || last[3] != "PXAT" {
		t.Errorf("the EX option must be logged as PXAT, got %v", last)
	}
}

// The reason for Registry.writeMu. Many clients write the SAME key at once. The
// log must record the writes in the order they were APPLIED, so the last logged
// value has to be the value the store ends with. Without the lock around
// "execute + log", two clients can apply A then B but log B then A, and a
// restart would bring back the wrong value.
//
// The window between "applied" and "logged" is tiny, so this test widens it on
// purpose with a test-only command that pauses right after writing. (It was
// checked by deleting the lock: the test then fails every time.)
func TestLogOrderMatchesExecutionOrder(t *testing.T) {
	for round := 0; round < 10; round++ {
		rec := &recorder{}
		r, _, _ := newTestRegistry(t, WithWriteHook(rec.hook))
		r.Register(Command{Name: "slowset", Arity: 3, Flags: FlagWrite,
			Fn: func(c *Context, args [][]byte) resp.Value {
				c.Store.Set(string(args[1]), store.NewString(args[2]), time.Time{})
				time.Sleep(200 * time.Microsecond) // the window in which another client can slip in
				return replyOK
			}})

		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					runAsFresh(r, "SLOWSET", "x", fmt.Sprintf("%d-%d", w, i))
				}
			}(w)
		}
		wg.Wait()

		logs := rec.all()
		lastLogged := logs[len(logs)-1][2]
		final := run(t, r, "GET", "x")
		if string(final.Bytes) != lastLogged {
			t.Fatalf("round %d: the store ends with %q but the log's last write is %q: "+
				"replaying the log would restore the wrong value", round, final.Bytes, lastLogged)
		}
	}
}

func TestBGRewriteAOFWithoutPersistence(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantErr(t, run(t, r, "BGREWRITEAOF"), "ERR the append-only file is not enabled")
}

func TestBGRewriteAOFCallsTheRewriteFunction(t *testing.T) {
	rec := &recorder{}
	var calls int
	r, _, _ := newTestRegistry(t,
		WithWriteHook(rec.hook),
		WithRewrite(func() error { calls++; return nil }),
	)

	wantReply(t, run(t, r, "BGREWRITEAOF"), resp.SimpleString("Append only file rewrite completed (synchronous, not in the background)"))
	if calls != 1 {
		t.Fatalf("rewrite function called %d times", calls)
	}
	if len(rec.all()) != 0 {
		t.Fatal("BGREWRITEAOF itself must not be written to the log")
	}
}

func TestBGRewriteAOFFailureIsReported(t *testing.T) {
	r, _, _ := newTestRegistry(t, WithRewrite(func() error { return errors.New("disk on fire") }))
	wantErr(t, run(t, r, "BGREWRITEAOF"), "ERR append-only file rewrite failed: disk on fire")
}

// While the rewrite function runs, no write command may complete: otherwise
// a write could land between the snapshot and the file swap and be lost.
func TestRewriteBlocksWrites(t *testing.T) {
	var writeDone atomic.Bool
	var r *Registry
	r, _, _ = newTestRegistry(t, WithRewrite(func() error {
		go func() {
			runAsFresh(r, "SET", "k", "v")
			writeDone.Store(true)
		}()
		time.Sleep(100 * time.Millisecond) // plenty of time for the write to sneak in, if it could
		if writeDone.Load() {
			return errors.New("a write completed while the rewrite was running")
		}
		return nil
	}))

	wantReply(t, run(t, r, "BGREWRITEAOF"), resp.SimpleString("Append only file rewrite completed (synchronous, not in the background)"))

	deadline := time.Now().Add(2 * time.Second)
	for !writeDone.Load() { // after the rewrite, the blocked write goes through
		if time.Now().After(deadline) {
			t.Fatal("the write never completed after the rewrite finished")
		}
		time.Sleep(time.Millisecond)
	}
	wantBulk(t, run(t, r, "GET", "k"), "v")
}

// Reads must keep working while a rewrite holds the write lock.
func TestRewriteDoesNotBlockReads(t *testing.T) {
	var r *Registry
	readReply := make(chan string, 1)
	r, _, _ = newTestRegistry(t, WithRewrite(func() error {
		go func() { readReply <- string(runAsFresh(r, "GET", "k").Bytes) }()
		select {
		case <-readReply:
			return nil
		case <-time.After(time.Second):
			return errors.New("a read was blocked by the rewrite")
		}
	}))
	run(t, r, "SET", "k", "v")
	wantReply(t, run(t, r, "BGREWRITEAOF"), resp.SimpleString("Append only file rewrite completed (synchronous, not in the background)"))
}

func TestContextNowIsFixedPerCommand(t *testing.T) {
	// Both the handler and the log must derive deadlines from the same
	// instant: SET ... EX 100 logs exactly start+100s.
	rec := &recorder{}
	r, _, clock := newTestRegistry(t, WithWriteHook(rec.hook))
	start := clock.Now()
	run(t, r, "SET", "k", "v", "EX", "100")

	got := rec.all()[0]
	want := strconv.FormatInt(start.Add(100*time.Second).UnixMilli(), 10)
	if got[4] != want {
		t.Fatalf("logged deadline %s, want %s", got[4], want)
	}
}

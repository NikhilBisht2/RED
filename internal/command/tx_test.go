package command

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/server"
)

// session returns a fresh client session. Transactions are per session, so a
// test that needs several clients makes several of these.
func session(id uint64) *server.Session { return &server.Session{ID: id} }

func TestMultiExecBasics(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := session(1)

	wantOK(t, runAs(r, s, "MULTI"))
	// Inside MULTI nothing runs; every command is acknowledged with QUEUED.
	wantReply(t, runAs(r, s, "SET", "a", "1"), resp.SimpleString("QUEUED"))
	wantReply(t, runAs(r, s, "INCR", "a"), resp.SimpleString("QUEUED"))
	wantReply(t, runAs(r, s, "GET", "a"), resp.SimpleString("QUEUED"))

	// Another client does not see the queued commands' effects yet.
	wantNull(t, run(t, r, "GET", "a"))

	got := runAs(r, s, "EXEC")
	wantReply(t, got, resp.Array(resp.SimpleString("OK"), resp.Integer(2), bulk("2")))

	// EXEC leaves transaction mode: commands run normally again.
	wantBulk(t, runAs(r, s, "GET", "a"), "2")
	wantErr(t, runAs(r, s, "EXEC"), "ERR EXEC without MULTI")
}

func TestMultiErrors(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := session(1)

	wantErr(t, runAs(r, s, "EXEC"), "ERR EXEC without MULTI")
	wantErr(t, runAs(r, s, "DISCARD"), "ERR DISCARD without MULTI")

	wantOK(t, runAs(r, s, "MULTI"))
	wantErr(t, runAs(r, s, "MULTI"), "ERR MULTI calls can not be nested")
	// The failed nested MULTI does not poison the transaction.
	runAs(r, s, "SET", "a", "1")
	wantReply(t, runAs(r, s, "EXEC"), resp.Array(resp.SimpleString("OK")))
}

func TestDiscard(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := session(1)

	runAs(r, s, "MULTI")
	runAs(r, s, "SET", "a", "1")
	wantOK(t, runAs(r, s, "DISCARD"))
	wantNull(t, runAs(r, s, "GET", "a")) // nothing ran, and we are out of MULTI
	wantErr(t, runAs(r, s, "EXEC"), "ERR EXEC without MULTI")
}

// A runtime error inside EXEC is reported in its slot; the other commands
// still run. (Redis has no rollback.)
func TestExecRuntimeErrorDoesNotStopOthers(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := session(1)
	run(t, r, "SET", "text", "abc")

	runAs(r, s, "MULTI")
	runAs(r, s, "SET", "a", "1")
	runAs(r, s, "INCR", "text") // fails when executed: not a number
	runAs(r, s, "SET", "b", "2")
	got := runAs(r, s, "EXEC")

	if got.Typ != resp.TypeArray || len(got.Array) != 3 {
		t.Fatalf("EXEC reply = %v", got)
	}
	wantOK(t, got.Array[0])
	wantErr(t, got.Array[1], "ERR value is not an integer")
	wantOK(t, got.Array[2])
	wantBulk(t, run(t, r, "GET", "b"), "2") // the command AFTER the failure ran
}

// A command that cannot even be queued poisons the transaction.
func TestExecAbortsAfterQueueingError(t *testing.T) {
	for name, bad := range map[string][]string{
		"unknown command": {"NOSUCHCOMMAND"},
		"wrong arity":     {"GET"},
	} {
		r, _, _ := newTestRegistry(t)
		s := session(1)
		runAs(r, s, "MULTI")
		runAs(r, s, "SET", "a", "1")
		wantErr(t, runAs(r, s, bad...), "ERR")
		wantErr(t, runAs(r, s, "EXEC"), "EXECABORT")
		wantNull(t, run(t, r, "GET", "a")) // nothing ran
		wantErr(t, runAs(r, s, "EXEC"), "ERR EXEC without MULTI")
		_ = name
	}
}

func TestTransactionsArePerSession(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s1, s2 := session(1), session(2)

	runAs(r, s1, "MULTI")
	runAs(r, s1, "SET", "a", "1")
	// s2 is not in a transaction: its command runs immediately.
	wantOK(t, runAs(r, s2, "SET", "b", "2"))
	wantBulk(t, runAs(r, s2, "GET", "b"), "2")
}

func TestTransactionWithCollections(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := session(1)
	runAs(r, s, "MULTI")
	runAs(r, s, "RPUSH", "l", "a", "b")
	runAs(r, s, "HSET", "h", "f", "v")
	runAs(r, s, "ZADD", "z", "1", "m")
	runAs(r, s, "LRANGE", "l", "0", "-1")
	got := runAs(r, s, "EXEC")
	wantReply(t, got, resp.Array(resp.Integer(2), resp.Integer(1), resp.Integer(1),
		resp.Array(bulk("a"), bulk("b"))))
}

// The write hook must see a transaction as ONE block: MULTI, the write commands
// that succeeded, EXEC. Reads and failed commands are not logged.
func TestExecIsLoggedAsABlock(t *testing.T) {
	var logged [][]string
	r, _, _ := newTestRegistry(t, WithWriteHook(func(_ time.Time, a [][]byte) error { logged = append(logged, asStrings(a)); return nil }))
	s := session(1)
	run(t, r, "SET", "text", "abc")
	logged = nil

	runAs(r, s, "MULTI")
	runAs(r, s, "SET", "a", "1")
	runAs(r, s, "GET", "a")     // read: not logged
	runAs(r, s, "INCR", "text") // will fail: not logged
	runAs(r, s, "INCR", "a")
	runAs(r, s, "EXEC")

	want := [][]string{{"MULTI"}, {"SET", "a", "1"}, {"INCR", "a"}, {"EXEC"}}
	if !reflect.DeepEqual(logged, want) {
		t.Fatalf("logged %v, want %v", logged, want)
	}
}

func TestEmptyAndReadOnlyTransactionsAreNotLogged(t *testing.T) {
	var logged [][]string
	r, _, _ := newTestRegistry(t, WithWriteHook(func(_ time.Time, a [][]byte) error { logged = append(logged, asStrings(a)); return nil }))
	s := session(1)

	runAs(r, s, "MULTI")
	wantReply(t, runAs(r, s, "EXEC"), resp.Array())
	runAs(r, s, "MULTI")
	runAs(r, s, "GET", "x")
	runAs(r, s, "EXEC")
	if len(logged) != 0 {
		t.Fatalf("nothing was written, yet logged %v", logged)
	}
}

// Replaying a logged block through a hook-less registry must reproduce the
// same data: this is exactly what happens at startup.
func TestLoggedTransactionReplays(t *testing.T) {
	var logged [][]string
	r, _, _ := newTestRegistry(t, WithWriteHook(func(_ time.Time, a [][]byte) error { logged = append(logged, asStrings(a)); return nil }))
	s := session(1)
	runAs(r, s, "MULTI")
	runAs(r, s, "SET", "a", "1")
	runAs(r, s, "INCR", "a")
	runAs(r, s, "EXEC")

	fresh, _, _ := newTestRegistry(t)
	replaySession := session(0)
	for _, c := range logged {
		runAs(fresh, replaySession, c...)
	}
	wantBulk(t, run(t, fresh, "GET", "a"), "2")
}

// The point of EXEC: no other client can ever observe the middle of a
// transaction. One goroutine keeps moving a unit between two keys inside
// MULTI/EXEC, so a + b is always 100. Readers using MGET (one atomic command)
// must never see anything else. Run with -race.
func TestExecIsIsolated(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "MSET", "a", "100", "b", "0")

	const rounds = 400
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 8)

	// Readers.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id uint64) {
			defer wg.Done()
			s := session(100 + id)
			for {
				select {
				case <-stop:
					return
				default:
				}
				got := runAs(r, s, "MGET", "a", "b")
				var a, b int
				fmt.Sscan(string(got.Array[0].Bytes), &a)
				fmt.Sscan(string(got.Array[1].Bytes), &b)
				if a+b != 100 {
					errs <- fmt.Errorf("saw a=%d b=%d: the middle of a transaction leaked", a, b)
					return
				}
			}
		}(uint64(i))
	}

	// The writer: each EXEC moves one unit from a to b.
	s := session(1)
	for i := 0; i < rounds; i++ {
		runAs(r, s, "MULTI")
		runAs(r, s, "DECR", "a")
		runAs(r, s, "INCR", "b")
		runAs(r, s, "EXEC")
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	wantBulk(t, run(t, r, "GET", "b"), fmt.Sprint(rounds))
}

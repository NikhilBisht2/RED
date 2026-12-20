package engine_test

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"red/internal/engine"
	"red/internal/persistence"
	"red/internal/resp"
	"red/internal/server"
)

// These tests are the proof that persistence works as a whole: they run real
// commands, "restart" the database by closing the engine and opening a new one
// on the same file, and compare what comes back.

// fakeClock lets tests move time without sleeping.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)} }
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

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// open starts an engine on path. It is closed automatically at the end of the
// test (Close is idempotent, so tests may also close it themselves).
func open(t *testing.T, path string, clock *fakeClock) *engine.Engine {
	t.Helper()
	e, err := engine.Open(engine.Config{
		AOFPath: path,
		Fsync:   persistence.FsyncNo,
		Clock:   clock.Now,
		Logger:  quiet,
	})
	if err != nil {
		t.Fatalf("engine.Open: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// do runs one command on the engine, as a client would.
func do(e *engine.Engine, s *server.Session, args ...string) resp.Value {
	bs := make([][]byte, len(args))
	for i, a := range args {
		bs[i] = []byte(a)
	}
	return e.Registry.Execute(bs, s)
}

func newSession() *server.Session { return server.NewSession(1, "test") }

// dump describes the whole database as sorted commands, so two databases can
// be compared for equality.
func dump(e *engine.Engine) []string {
	var out []string
	for _, c := range persistence.Snapshot(e.Store) {
		parts := make([]string, len(c))
		for i, a := range c {
			parts[i] = string(a)
		}
		out = append(out, strings.Join(parts, " "))
	}
	sort.Strings(out)
	return out
}

func wantBulk(t *testing.T, got resp.Value, want string) {
	t.Helper()
	if got.Typ != resp.TypeBulkString || got.IsNull || string(got.Bytes) != want {
		t.Fatalf("got %+v, want bulk %q", got, want)
	}
}

func wantInt(t *testing.T, got resp.Value, want int64) {
	t.Helper()
	if got.Typ != resp.TypeInteger || got.Num != want {
		t.Fatalf("got %+v, want integer %d", got, want)
	}
}

func wantNull(t *testing.T, got resp.Value) {
	t.Helper()
	if !got.IsNull {
		t.Fatalf("got %+v, want null", got)
	}
}

func logFile(t *testing.T) string { return filepath.Join(t.TempDir(), "appendonly.aof") }

func TestDisabledPersistence(t *testing.T) {
	e, err := engine.Open(engine.Config{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if e.AOF != nil {
		t.Fatal("without a path there must be no AOF")
	}
	s := newSession()
	do(e, s, "SET", "k", "v")
	wantBulk(t, do(e, s, "GET", "k"), "v")
	if v := do(e, s, "BGREWRITEAOF"); v.Typ != resp.TypeError {
		t.Fatalf("BGREWRITEAOF without persistence = %+v", v)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEveryTypeSurvivesARestart(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()

	do(e, s, "SET", "str", "hello")
	do(e, s, "SET", "bin", "a\r\nb\x00c")
	do(e, s, "INCR", "counter")
	do(e, s, "INCR", "counter")
	do(e, s, "RPUSH", "list", "a", "b", "c")
	do(e, s, "LPUSH", "list", "z")
	do(e, s, "LPOP", "list")
	do(e, s, "HSET", "hash", "name", "nikhil", "city", "x")
	do(e, s, "HINCRBY", "hash", "visits", "5")
	do(e, s, "ZADD", "zset", "1.5", "a", "2", "b", "-3", "c")
	do(e, s, "ZINCRBY", "zset", "10", "b")
	do(e, s, "SET", "gone", "x")
	do(e, s, "DEL", "gone")
	before := dump(e)
	e.Close()

	e2 := open(t, path, clock)
	if got := dump(e2); !reflect.DeepEqual(got, before) {
		t.Fatalf("data changed across the restart:\n before %q\n after  %q", before, got)
	}
	s2 := newSession()
	wantBulk(t, do(e2, s2, "GET", "str"), "hello")
	wantBulk(t, do(e2, s2, "GET", "bin"), "a\r\nb\x00c")
	wantBulk(t, do(e2, s2, "GET", "counter"), "2")
	wantInt(t, do(e2, s2, "LLEN", "list"), 3)
	wantBulk(t, do(e2, s2, "LINDEX", "list", "0"), "a")
	wantBulk(t, do(e2, s2, "HGET", "hash", "visits"), "5")
	wantBulk(t, do(e2, s2, "ZSCORE", "zset", "b"), "12")
	wantNull(t, do(e2, s2, "GET", "gone"))
	if e2.Replay.Commands == 0 {
		t.Fatal("the restart should have replayed commands")
	}
}

// The main reason for rewriting relative expiries as absolute ones.
func TestExpiryIsAnAbsoluteDeadlineAcrossRestarts(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()

	do(e, s, "SET", "a", "v", "EX", "100")
	do(e, s, "SETEX", "b", "100", "v")
	do(e, s, "PSETEX", "c", "100000", "v")
	do(e, s, "SET", "d", "v")
	do(e, s, "EXPIRE", "d", "100")
	do(e, s, "SET", "f", "v")
	do(e, s, "EXPIREAT", "f", strconv.FormatInt(clock.Now().Unix()+100, 10))
	do(e, s, "RPUSH", "l", "x")
	do(e, s, "PEXPIRE", "l", "100000")
	do(e, s, "SET", "forever", "v")
	do(e, s, "SET", "was-temp", "v", "EX", "100")
	do(e, s, "PERSIST", "was-temp")
	e.Close()

	// The server is down for 40 seconds. 60 seconds of life must remain, NOT 100.
	clock.Advance(40 * time.Second)
	e2 := open(t, path, clock)
	s2 := newSession()
	for _, k := range []string{"a", "b", "c", "d", "f", "l"} {
		wantInt(t, do(e2, s2, "TTL", k), 60)
	}
	wantInt(t, do(e2, s2, "TTL", "forever"), -1)
	wantInt(t, do(e2, s2, "TTL", "was-temp"), -1)
	e2.Close()

	// Down for another 100 seconds: the keys with deadlines are gone, the others stay.
	clock.Advance(100 * time.Second)
	e3 := open(t, path, clock)
	s3 := newSession()
	for _, k := range []string{"a", "b", "c", "d", "f", "l"} {
		wantInt(t, do(e3, s3, "EXISTS", k), 0)
	}
	wantInt(t, do(e3, s3, "EXISTS", "forever"), 1)
	wantInt(t, do(e3, s3, "EXISTS", "was-temp"), 1)
}

// Opening the database must not write to the log: that would double the file
// at every restart.
func TestReplayDoesNotReLog(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()
	do(e, s, "SET", "a", "1")
	do(e, s, "INCR", "a")
	e.Close()

	size := func() int64 { info, _ := os.Stat(path); return info.Size() }
	before := size()
	for i := 0; i < 3; i++ {
		open(t, path, clock).Close()
	}
	if size() != before {
		t.Fatalf("restarts changed the log size: %d -> %d", before, size())
	}
}

// Commands that fail, and commands that only read, must not reach the log.
func TestOnlySuccessfulWritesAreLogged(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()
	do(e, s, "SET", "text", "abc")
	do(e, s, "INCR", "text")       // error
	do(e, s, "GET", "text")        // read
	do(e, s, "LPUSH", "text", "x") // WRONGTYPE
	do(e, s, "PING")
	do(e, s, "PUBLISH", "c", "m")
	e.Close()

	data, _ := os.ReadFile(path)
	// One time marker (the clock never moved) and the one successful SET.
	want := fmt.Sprintf("*2\r\n$7\r\nAOFTIME\r\n$13\r\n%d\r\n", clock.Now().UnixMilli()) +
		"*3\r\n$3\r\nSET\r\n$4\r\ntext\r\n$3\r\nabc\r\n"
	if got := string(data); got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestFlushAllIsReplayed(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()
	do(e, s, "SET", "a", "1")
	do(e, s, "RPUSH", "l", "x")
	do(e, s, "FLUSHALL")
	do(e, s, "SET", "after", "2")
	e.Close()

	e2 := open(t, path, clock)
	if got := dump(e2); !reflect.DeepEqual(got, []string{"SET after 2"}) {
		t.Fatalf("after restart: %q", got)
	}
}

func TestTransactionsSurviveARestart(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()
	do(e, s, "SET", "a", "10")
	do(e, s, "MULTI")
	do(e, s, "DECR", "a")
	do(e, s, "INCR", "b")
	do(e, s, "EXEC")
	do(e, s, "SET", "c", "after")
	before := dump(e)
	e.Close()

	e2 := open(t, path, clock)
	if got := dump(e2); !reflect.DeepEqual(got, before) {
		t.Fatalf("before %q, after %q", before, got)
	}
	wantBulk(t, do(e2, newSession(), "GET", "a"), "9")
	wantBulk(t, do(e2, newSession(), "GET", "b"), "1")
}

// A crash in the middle of writing a transaction must leave NONE of it applied,
// and must leave a log that new commands can safely be appended to.
func TestCrashInsideATransactionAppliesNothing(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()
	do(e, s, "SET", "a", "10")
	do(e, s, "MULTI")
	do(e, s, "DECR", "a")
	do(e, s, "INCR", "b")
	do(e, s, "EXEC")
	e.Close()

	// Simulate the crash: chop off the final EXEC ("*1\r\n$4\r\nEXEC\r\n" is 14 bytes).
	data, _ := os.ReadFile(path)
	os.WriteFile(path, data[:len(data)-14], 0o644)

	e2 := open(t, path, clock)
	if !e2.Replay.DroppedTx {
		t.Fatalf("replay should report the dropped transaction: %+v", e2.Replay)
	}
	s2 := newSession()
	wantBulk(t, do(e2, s2, "GET", "a"), "10") // the DECR did NOT happen
	wantNull(t, do(e2, s2, "GET", "b"))       // neither did the INCR

	// New writes after the repair must survive yet another restart, which they
	// would not if the dangling MULTI were still in the file.
	do(e2, s2, "SET", "new", "value")
	e2.Close()
	e3 := open(t, path, clock)
	wantBulk(t, do(e3, newSession(), "GET", "new"), "value")
	wantBulk(t, do(e3, newSession(), "GET", "a"), "10")
}

func TestTornTailIsRepairedAtStartup(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()
	do(e, s, "SET", "a", "1")
	do(e, s, "SET", "b", "2")
	e.Close()

	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("*3\r\n$3\r\nSET\r\n$1\r\nc\r\n$5\r\nhel") // the power failed here
	f.Close()

	e2 := open(t, path, clock)
	if !e2.Replay.Truncated {
		t.Fatalf("expected a repair: %+v", e2.Replay)
	}
	wantBulk(t, do(e2, newSession(), "GET", "b"), "2")
	wantNull(t, do(e2, newSession(), "GET", "c"))
}

func TestCorruptLogRefusesToStart(t *testing.T) {
	path := logFile(t)
	os.WriteFile(path, []byte("*1\r\n$4\r\nPING\r\n*notanumber\r\n"), 0o644)
	if _, err := engine.Open(engine.Config{AOFPath: path, Fsync: persistence.FsyncNo, Logger: quiet}); err == nil {
		t.Fatal("a corrupt log in the middle must stop the server from starting")
	}
}

func TestBadFsyncPolicyIsRejected(t *testing.T) {
	_, err := engine.Open(engine.Config{AOFPath: logFile(t), Logger: quiet}) // Fsync left unset
	if err == nil {
		t.Fatal("an unset fsync policy must be an error")
	}
}

// BGREWRITEAOF shrinks the log and must not change what a restart restores.
func TestBGRewriteAOFEndToEnd(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()

	do(e, s, "SET", "n", "0")
	for i := 0; i < 300; i++ {
		do(e, s, "INCR", "n")
	}
	do(e, s, "RPUSH", "list", "a", "b", "c")
	do(e, s, "HSET", "hash", "f1", "v1", "f2", "v2")
	do(e, s, "ZADD", "zset", "1", "a", "2", "b")
	do(e, s, "SET", "temp", "v", "EX", "500")
	do(e, s, "RPUSH", "listttl", "x")
	do(e, s, "EXPIRE", "listttl", "500")
	do(e, s, "SET", "removed", "x")
	do(e, s, "DEL", "removed")

	size := func() int64 { info, _ := os.Stat(path); return info.Size() }
	big := size()
	before := dump(e)

	if v := do(e, s, "BGREWRITEAOF"); v.Typ == resp.TypeError {
		t.Fatalf("BGREWRITEAOF failed: %s", v.Bytes)
	}
	if small := size(); small*5 > big {
		t.Fatalf("the log barely shrank: %d -> %d", big, small)
	}
	if got := dump(e); !reflect.DeepEqual(got, before) {
		t.Fatalf("the rewrite changed the live data: %q vs %q", got, before)
	}

	// Writes after the rewrite keep being logged, to the new file.
	do(e, s, "INCR", "n")
	do(e, s, "SET", "post", "rewrite")
	want := dump(e)
	e.Close()

	clock.Advance(100 * time.Second)
	e2 := open(t, path, clock)
	// Compare with the TTL-bearing keys excluded from raw equality: their
	// absolute deadlines are identical, so the dump (which prints deadlines)
	// must match exactly.
	if got := dump(e2); !reflect.DeepEqual(got, want) {
		t.Fatalf("restart after a rewrite lost data:\n want %q\n got  %q", want, got)
	}
	s2 := newSession()
	wantBulk(t, do(e2, s2, "GET", "n"), "301")
	wantInt(t, do(e2, s2, "TTL", "temp"), 400)
	wantInt(t, do(e2, s2, "TTL", "listttl"), 400)
}

// Writes racing with a rewrite must never be lost or applied twice.
func TestRewriteRacingWithWrites(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)

	const workers, each = 4, 150
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := newSession()
			for i := 0; i < each; i++ {
				do(e, s, "INCR", "counter")
				do(e, s, "RPUSH", "events", fmt.Sprint(i))
			}
		}()
	}
	for r := 0; r < 5; r++ { // rewrite repeatedly while the writers run
		do(e, newSession(), "BGREWRITEAOF")
		time.Sleep(time.Millisecond)
	}
	wg.Wait()

	total := int64(workers * each)
	wantBulk(t, do(e, newSession(), "GET", "counter"), fmt.Sprint(total))
	e.Close()

	e2 := open(t, path, clock)
	s := newSession()
	wantBulk(t, do(e2, s, "GET", "counter"), fmt.Sprint(total)) // a lost or doubled INCR shows up here
	wantInt(t, do(e2, s, "LLEN", "events"), total)
}

// The log must record writes in the order they were applied, so a restart
// restores exactly what clients last saw, even with many writers on one key.
func TestRestartRestoresTheLastWrittenValues(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s := newSession()
			for i := 0; i < 300; i++ {
				key := "k" + strconv.Itoa(i%5)
				do(e, s, "SET", key, fmt.Sprintf("%d-%d", w, i))
				do(e, s, "HSET", "h", key, fmt.Sprintf("%d-%d", w, i))
			}
		}(w)
	}
	wg.Wait()
	before := dump(e)
	e.Close()

	e2 := open(t, path, clock)
	if got := dump(e2); !reflect.DeepEqual(got, before) {
		t.Fatalf("the restored data differs from what clients last saw:\n before %q\n after  %q", before, got)
	}
}

func TestSessionlessReplayOfMultiBlocks(t *testing.T) {
	// A log containing a complete MULTI block must replay even though no real
	// client exists: the engine supplies a session for the replay.
	path := logFile(t)
	os.WriteFile(path, []byte(
		"*1\r\n$5\r\nMULTI\r\n"+
			"*3\r\n$3\r\nSET\r\n$1\r\na\r\n$1\r\n1\r\n"+
			"*1\r\n$4\r\nEXEC\r\n"), 0o644)
	e := open(t, path, newClock())
	wantBulk(t, do(e, newSession(), "GET", "a"), "1")
}

// The scenario that made the log record time. SET NX only succeeds here
// because the old value had expired BY THEN. A replay that judged expiry by
// today's clock, or by a frozen one, would make the NX fail and bring back the
// wrong value.
func TestReplayFollowsTheOriginalTimeline(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()

	wantOKReply(t, do(e, s, "SET", "a", "old", "PX", "100"))
	clock.Advance(200 * time.Millisecond) // "a" has expired
	wantOKReply(t, do(e, s, "SET", "a", "new", "NX"))
	wantBulk(t, do(e, s, "GET", "a"), "new")

	// PERSIST only works while the key is alive: do it in time, then let the
	// original deadline pass.
	do(e, s, "SET", "b", "v", "PX", "1000")
	clock.Advance(500 * time.Millisecond)
	wantInt(t, do(e, s, "PERSIST", "b"), 1)
	clock.Advance(time.Hour)
	e.Close()

	e2 := open(t, path, clock)
	s2 := newSession()
	wantBulk(t, do(e2, s2, "GET", "a"), "new") // the NX that followed the expiry was replayed correctly
	wantBulk(t, do(e2, s2, "GET", "b"), "v")   // the PERSIST happened before the deadline, so b is permanent
	wantInt(t, do(e2, s2, "TTL", "b"), -1)
}

func wantOKReply(t *testing.T, got resp.Value) {
	t.Helper()
	if got.Typ != resp.TypeSimpleString || string(got.Bytes) != "OK" {
		t.Fatalf("got %+v, want OK", got)
	}
}

// The timestamps survive a rewrite too: after BGREWRITEAOF the snapshot has
// none, and the first command appended afterwards writes a fresh marker.
func TestTimelineAfterARewrite(t *testing.T) {
	path, clock := logFile(t), newClock()
	e := open(t, path, clock)
	s := newSession()

	do(e, s, "SET", "keep", "v", "EX", "1000")
	do(e, s, "BGREWRITEAOF")
	clock.Advance(10 * time.Second)
	do(e, s, "SET", "temp", "v", "PX", "100")
	clock.Advance(time.Second) // temp expired
	do(e, s, "SET", "temp", "second", "NX")
	e.Close()

	e2 := open(t, path, clock)
	s2 := newSession()
	wantBulk(t, do(e2, s2, "GET", "temp"), "second")
	wantInt(t, do(e2, s2, "TTL", "keep"), 989)
}

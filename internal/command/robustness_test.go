package command

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
)

// ---------- MSET / MGET atomicity ----------

// One goroutine keeps overwriting three keys with the same number using MSET;
// another reads them with MGET. If either command were not atomic, the reader
// would sooner or later see three different numbers. Run with -race.
func TestMSetMGetAreAtomic(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "MSET", "a", "0", "b", "0", "c", "0"))

	const rounds = 20000
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s := session(1)
		for i := 1; i <= rounds; i++ {
			v := fmt.Sprint(i)
			runAs(r, s, "MSET", "a", v, "b", v, "c", v)
		}
	}()
	go func() {
		defer wg.Done()
		s := session(2)
		for i := 0; i < rounds; i++ {
			got := runAs(r, s, "MGET", "a", "b", "c")
			if got.Typ != resp.TypeArray || len(got.Array) != 3 {
				t.Errorf("MGET gave %s", show(got))
				return
			}
			a, b, c := got.Array[0].Bytes, got.Array[1].Bytes, got.Array[2].Bytes
			if string(a) != string(b) || string(b) != string(c) {
				t.Errorf("torn read: a=%s b=%s c=%s", a, b, c)
				return
			}
		}
	}()
	wg.Wait()
}

func TestMSetClearsTTLAndOverwritesAnyType(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "SET", "k", "v", "EX", "100"))
	putList(st, "l")
	wantOK(t, run(t, r, "MSET", "k", "new", "l", "str", "k", "newer")) // later pair wins
	wantBulk(t, run(t, r, "GET", "k"), "newer")
	wantBulk(t, run(t, r, "GET", "l"), "str")
	wantInt(t, run(t, r, "TTL", "k"), -1)
}

func TestMGetNullsForMissingAndNonStrings(t *testing.T) {
	r, st, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "SET", "s", "x"))
	putList(st, "l")
	wantReply(t, run(t, r, "MGET", "s", "missing", "l"),
		resp.Array(bulk("x"), resp.NullBulk(), resp.NullBulk()))
}

// ---------- EXPIRE options ----------

func TestExpireRejectsUnknownOptions(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "SET", "k", "v"))
	for _, cmd := range []string{"EXPIRE", "PEXPIRE", "EXPIREAT", "PEXPIREAT"} {
		wantErr(t, run(t, r, cmd, "k", "100", "BOGUS"), "ERR Unsupported option BOGUS")
	}
	wantInt(t, run(t, r, "TTL", "k"), -1) // a rejected command changed nothing
}

func TestExpireIncompatibleOptions(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantOK(t, run(t, r, "SET", "k", "v"))
	for _, combo := range [][]string{{"NX", "XX"}, {"NX", "GT"}, {"NX", "LT"}} {
		wantErr(t, run(t, r, append([]string{"EXPIRE", "k", "100"}, combo...)...),
			"ERR NX and XX, GT or LT options at the same time are not compatible")
	}
	wantErr(t, run(t, r, "EXPIRE", "k", "100", "GT", "LT"),
		"ERR GT and LT options at the same time are not compatible")
}

func TestExpireOptionSemantics(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	// No TTL yet: NX sets, XX/GT refuse, LT sets (no TTL = infinite).
	wantOK(t, run(t, r, "SET", "k", "v"))
	wantInt(t, run(t, r, "EXPIRE", "k", "100", "XX"), 0)
	wantInt(t, run(t, r, "EXPIRE", "k", "100", "GT"), 0)
	wantInt(t, run(t, r, "TTL", "k"), -1)
	wantInt(t, run(t, r, "EXPIRE", "k", "100", "NX"), 1)
	wantInt(t, run(t, r, "TTL", "k"), 100)

	// Has a TTL: NX refuses, XX sets.
	wantInt(t, run(t, r, "EXPIRE", "k", "200", "NX"), 0)
	wantInt(t, run(t, r, "TTL", "k"), 100)
	wantInt(t, run(t, r, "EXPIRE", "k", "150", "XX"), 1)
	wantInt(t, run(t, r, "TTL", "k"), 150)

	// GT only extends, LT only shortens (options are case-insensitive).
	wantInt(t, run(t, r, "EXPIRE", "k", "100", "gt"), 0)
	wantInt(t, run(t, r, "EXPIRE", "k", "300", "gt"), 1)
	wantInt(t, run(t, r, "TTL", "k"), 300)
	wantInt(t, run(t, r, "EXPIRE", "k", "400", "lt"), 0)
	wantInt(t, run(t, r, "EXPIRE", "k", "50", "lt"), 1)
	wantInt(t, run(t, r, "TTL", "k"), 50)

	// XX + LT must satisfy both: needs a TTL AND a shorter one.
	wantInt(t, run(t, r, "EXPIRE", "k", "10", "XX", "LT"), 1)
	wantInt(t, run(t, r, "EXPIRE", "k", "20", "XX", "LT"), 0)

	// A missing key is 0 whatever the option.
	wantInt(t, run(t, r, "EXPIRE", "nope", "10", "NX"), 0)
}

func TestExpireOptionsSurviveInTheLog(t *testing.T) {
	var logged [][]string
	r, _, _ := newTestRegistry(t, WithWriteHook(func(_ time.Time, a [][]byte) error {
		logged = append(logged, asStrings(a))
		return nil
	}))
	wantOK(t, run(t, r, "SET", "k", "v"))
	wantInt(t, run(t, r, "EXPIRE", "k", "100", "NX"), 1)
	last := logged[len(logged)-1]
	if last[0] != "PEXPIREAT" || last[len(last)-1] != "NX" {
		t.Fatalf("logged %v; want PEXPIREAT ... NX so replay makes the same decision", last)
	}
}

// ---------- TTL rounding (documents that we deliberately match Redis) ----------

func TestTTLRoundsToNearestSecondLikeRedis(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want int64
	}{
		{400 * time.Millisecond, 0},
		{499 * time.Millisecond, 0},
		{500 * time.Millisecond, 1},
		{999 * time.Millisecond, 1},
		{1000 * time.Millisecond, 1},
		{1499 * time.Millisecond, 1},
		{1500 * time.Millisecond, 2},
		{1999 * time.Millisecond, 2},
	} {
		if got := ttlSeconds(c.d); got != c.want {
			t.Errorf("ttlSeconds(%v) = %d, want %d", c.d, got, c.want)
		}
	}
}

// ---------- persistence failure contract ----------

// failingLog is a fake log whose health the test controls.
type failingLog struct {
	mu       sync.Mutex
	err      error // sticky failure: reported by health and by every later hook call
	failNext error // if set, the NEXT hook call fails with it (and err becomes sticky)
	logged   [][]string
	healed   bool
	appends  int
}

func (f *failingLog) hook(_ time.Time, a [][]byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appends++
	if f.err == nil && f.failNext != nil {
		f.err = f.failNext // like the real AOF: the first failure sticks
	}
	if f.err != nil {
		return f.err
	}
	f.logged = append(f.logged, asStrings(a))
	return nil
}

func (f *failingLog) health() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *failingLog) breakIt(err error)    { f.mu.Lock(); f.err = err; f.mu.Unlock() }
func (f *failingLog) failOnNext(err error) { f.mu.Lock(); f.failNext = err; f.mu.Unlock() }

func newFailingRegistry(t *testing.T) (*Registry, *failingLog) {
	t.Helper()
	fl := &failingLog{}
	r, _, _ := newTestRegistry(t,
		WithWriteHook(fl.hook),
		WithPersistenceHealth(fl.health),
		WithRewrite(func() error { fl.breakIt(nil); return nil }),
	)
	return r, fl
}

func TestLogFailureIsReportedNotAcknowledged(t *testing.T) {
	r, fl := newFailingRegistry(t)
	wantOK(t, run(t, r, "SET", "before", "1"))

	// The disk fails exactly while this write is being logged.
	fl.failOnNext(errors.New("no space left on device"))
	got := run(t, r, "SET", "k", "v")
	wantErr(t, got, "MISCONF")
	if !strings.Contains(string(got.Bytes), "no space left") || !strings.Contains(string(got.Bytes), "NOT persisted") {
		t.Fatalf("error should say why and that the write is not persisted: %s", show(got))
	}
}

func TestWritesAreRefusedWhileLogIsBroken(t *testing.T) {
	r, fl := newFailingRegistry(t)
	wantOK(t, run(t, r, "SET", "keep", "1"))
	fl.breakIt(errors.New("I/O error"))
	before := fl.appends

	for _, cmd := range [][]string{
		{"SET", "a", "1"}, {"INCR", "n"}, {"DEL", "keep"}, {"MSET", "x", "1"},
		{"EXPIRE", "keep", "10"}, {"LPUSH", "l", "x"}, {"FLUSHALL"},
	} {
		wantErr(t, run(t, r, cmd...), "MISCONF")
	}
	// Refused up front: nothing ran, nothing was even offered to the log.
	if fl.appends != before {
		t.Errorf("refused writes still reached the log hook (%d -> %d)", before, fl.appends)
	}
	wantBulk(t, run(t, r, "GET", "keep"), "1") // data untouched by the refused DEL / FLUSHALL
	wantNull(t, run(t, r, "GET", "a"))         // refused SET never applied

	// Reads and housekeeping still work.
	wantReply(t, run(t, r, "PING"), resp.SimpleString("PONG"))
	wantReply(t, run(t, r, "MGET", "keep"), resp.Array(bulk("1")))
}

func TestBGRewriteAOFRecoversWrites(t *testing.T) {
	r, fl := newFailingRegistry(t)
	fl.breakIt(errors.New("disk full"))
	wantErr(t, run(t, r, "SET", "k", "v"), "MISCONF")

	got := run(t, r, "BGREWRITEAOF") // exempt from the check: it is the way back
	if got.Typ != resp.TypeSimpleString {
		t.Fatalf("BGREWRITEAOF should still run while the log is broken, got %s", show(got))
	}
	wantOK(t, run(t, r, "SET", "k", "v2"))
	wantBulk(t, run(t, r, "GET", "k"), "v2")
}

func TestBGRewriteAOFReplyDoesNotClaimItRunsInTheBackground(t *testing.T) {
	r, _ := newFailingRegistry(t)
	got := run(t, r, "BGREWRITEAOF")
	if strings.Contains(strings.ToLower(string(got.Bytes)), "background append only file rewriting started") {
		t.Fatalf("reply is misleading: %s", show(got))
	}
}

func TestTransactionRefusedWhenLogBroken(t *testing.T) {
	r, fl := newFailingRegistry(t)
	s := session(1)
	wantOK(t, runAs(r, s, "MULTI"))
	runAs(r, s, "SET", "a", "1")
	runAs(r, s, "INCR", "a")
	fl.breakIt(errors.New("I/O error"))
	wantErr(t, runAs(r, s, "EXEC"), "MISCONF")
	wantNull(t, run(t, r, "GET", "a")) // nothing of the transaction ran
}

func TestLogFailureDuringExecIsReported(t *testing.T) {
	r, fl := newFailingRegistry(t)
	s := session(1)
	wantOK(t, runAs(r, s, "MULTI"))
	runAs(r, s, "SET", "a", "1")
	// Healthy when EXEC starts, but the log fails while the block is written.
	fl.failOnNext(errors.New("EIO"))
	got := runAs(r, s, "EXEC")
	wantErr(t, got, "MISCONF")
	if !strings.Contains(string(got.Bytes), "NOT persisted") {
		t.Fatalf("want the not-persisted message, got %s", show(got))
	}
	wantErr(t, run(t, r, "SET", "b", "1"), "MISCONF") // and the log stays broken
}

func TestReadOnlyTransactionIgnoresBrokenLog(t *testing.T) {
	r, fl := newFailingRegistry(t)
	wantOK(t, run(t, r, "SET", "a", "1"))
	fl.breakIt(errors.New("EIO"))
	s := session(1)
	wantOK(t, runAs(r, s, "MULTI"))
	runAs(r, s, "GET", "a")
	got := runAs(r, s, "EXEC")
	wantReply(t, got, resp.Array(bulk("1")))
}

// ---------- CONFIG GET / INFO report the real configuration ----------

func TestConfigGetReportsRuntimeSettings(t *testing.T) {
	r, _, _ := newTestRegistry(t, WithSettings(map[string]string{"appendonly": "yes", "appendfsync": "always"}))
	wantReply(t, run(t, r, "CONFIG", "GET", "appendonly"), resp.Array(bulk("appendonly"), bulk("yes")))
	wantReply(t, run(t, r, "CONFIG", "GET", "append*"), resp.Array(
		bulk("appendfsync"), bulk("always"), bulk("appendonly"), bulk("yes")))
	// Defaults remain for anything not overridden.
	wantReply(t, run(t, r, "CONFIG", "GET", "save"), resp.Array(bulk("save"), bulk("")))
}

func TestConfigGetDefaultsToAppendonlyNo(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantReply(t, run(t, r, "CONFIG", "GET", "appendonly"), resp.Array(bulk("appendonly"), bulk("no")))
}

func TestInfoReportsPersistenceStatus(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	if got := string(run(t, r, "INFO").Bytes); !strings.Contains(got, "aof_enabled:0") {
		t.Errorf("no persistence: want aof_enabled:0 in\n%s", got)
	}

	r2, fl := newFailingRegistry(t)
	if got := string(run(t, r2, "INFO").Bytes); !strings.Contains(got, "aof_enabled:1") || !strings.Contains(got, "aof_last_write_status:ok") {
		t.Errorf("healthy log: unexpected INFO\n%s", got)
	}
	fl.breakIt(errors.New("disk full"))
	got := string(run(t, r2, "INFO").Bytes)
	if !strings.Contains(got, "aof_last_write_status:err") || !strings.Contains(got, "aof_last_error:disk full") {
		t.Errorf("broken log: unexpected INFO\n%s", got)
	}
}

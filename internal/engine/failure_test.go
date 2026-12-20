package engine_test

import (
	"strings"
	"testing"

	"red/internal/engine"
	"red/internal/resp"
)

func wantMisconf(t *testing.T, got resp.Value) {
	t.Helper()
	if got.Typ != resp.TypeError || !strings.HasPrefix(string(got.Bytes), "MISCONF") {
		t.Fatalf("got %v %q, want a MISCONF error", got.Typ, got.Bytes)
	}
}

// When the log can no longer be written, the server must stop acknowledging
// writes, must keep serving reads, and a restart must show exactly the data
// that was acknowledged before the failure.
func TestBrokenLogRefusesWritesAndRestartKeepsAcknowledgedData(t *testing.T) {
	path := logFile(t)
	clock := newClock()
	e := open(t, path, clock)
	s := newSession()

	if r := do(e, s, "SET", "acked", "1"); r.Typ != resp.TypeSimpleString {
		t.Fatalf("SET before the failure: %v", r)
	}

	// Closing the log under a running engine makes every later write to it fail.
	if err := e.AOF.Close(); err != nil {
		t.Fatal(err)
	}

	wantMisconf(t, do(e, s, "SET", "late", "2"))
	wantMisconf(t, do(e, s, "INCR", "counter"))
	wantMisconf(t, do(e, s, "MSET", "x", "1", "y", "2"))
	wantBulk(t, do(e, s, "GET", "acked"), "1") // reads keep working
	wantNull(t, do(e, s, "GET", "late"))       // a refused write never ran

	info := string(do(e, s, "INFO").Bytes)
	if !strings.Contains(info, "aof_last_write_status:err") {
		t.Errorf("INFO should report the failure:\n%s", info)
	}

	e2 := open(t, path, clock)
	s2 := newSession()
	wantBulk(t, do(e2, s2, "GET", "acked"), "1")
	wantNull(t, do(e2, s2, "GET", "late"))
	wantNull(t, do(e2, s2, "GET", "counter"))
}

func TestConfigGetAndInfoReflectTheRealConfiguration(t *testing.T) {
	// With an AOF.
	e := open(t, logFile(t), newClock())
	s := newSession()
	got := do(e, s, "CONFIG", "GET", "appendonly")
	if len(got.Array) != 2 || string(got.Array[1].Bytes) != "yes" {
		t.Fatalf("CONFIG GET appendonly with -aof = %v, want yes", got.Array)
	}
	if got := do(e, s, "CONFIG", "GET", "appendfsync"); len(got.Array) != 2 || string(got.Array[1].Bytes) != "no" {
		t.Fatalf("CONFIG GET appendfsync = %v, want the configured policy (no)", got.Array)
	}
	if info := string(do(e, s, "INFO").Bytes); !strings.Contains(info, "aof_enabled:1") || !strings.Contains(info, "aof_last_write_status:ok") {
		t.Errorf("INFO of a healthy AOF:\n%s", info)
	}

	// Without an AOF.
	plain, err := engine.Open(engine.Config{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	got = do(plain, newSession(), "CONFIG", "GET", "appendonly")
	if len(got.Array) != 2 || string(got.Array[1].Bytes) != "no" {
		t.Fatalf("CONFIG GET appendonly without -aof = %v, want no", got.Array)
	}
}

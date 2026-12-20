package persistence

import (
	"errors"
	"os"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/store"
)

// breakLog swaps the AOF's file for a read-only handle on the same path, so
// every following write fails with a real operating-system error (EBADF),
// exactly like a disk error would. It simulates a fault without needing root or
// a full disk.
func breakLog(t *testing.T, a *AOF) {
	t.Helper()
	ro, err := os.Open(a.opts.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	a.mu.Lock()
	old := a.f
	a.f, a.w = ro, resp.NewWriter(ro)
	a.mu.Unlock()
	old.Close()
}

func TestAppendReportsWriteFailure(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	if err := a.Append(time.Time{}, args("SET", "ok", "1")); err != nil {
		t.Fatalf("healthy Append = %v", err)
	}
	if a.Health() != nil || a.Err() != nil {
		t.Fatal("log should start healthy")
	}

	breakLog(t, a)
	err := a.Append(time.Time{}, args("SET", "lost", "2"))
	if err == nil {
		t.Fatal("Append on a broken file returned nil: the caller would acknowledge a write that is not logged")
	}
	if a.Err() == nil || a.Health() == nil {
		t.Fatal("failure was not remembered")
	}
}

func TestFailureIsStickyAndStopsFurtherWrites(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	a.Append(time.Time{}, args("SET", "ok", "1"))
	breakLog(t, a)
	first := a.Append(time.Time{}, args("SET", "x", "1"))
	if first == nil {
		t.Fatal("expected a failure")
	}

	// Put a working file back WITHOUT a rewrite: the AOF must still refuse,
	// because the old file may now end in half a record.
	f, err := openAppend(path)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.f, a.w = f, resp.NewWriter(f)
	a.mu.Unlock()

	if err := a.Append(time.Time{}, args("SET", "after", "1")); !errors.Is(err, first) {
		t.Fatalf("Append after a failure = %v, want the original error %v", err, first)
	}
	if got := readLog(t, path); len(got) != 1 {
		t.Fatalf("log has %d commands, want only the one written before the failure", len(got))
	}
}

func TestRewriteHealsAFailedLog(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	st := store.NewMemory()
	st.Set("ok", store.NewString([]byte("1")), time.Time{})
	a.Append(time.Time{}, args("SET", "ok", "1"))

	breakLog(t, a)
	// This write reached memory but not the log: the very situation to repair.
	st.Set("unlogged", store.NewString([]byte("2")), time.Time{})
	if err := a.Append(time.Time{}, args("SET", "unlogged", "2")); err == nil {
		t.Fatal("expected a failure")
	}

	if err := a.Rewrite(st); err != nil {
		t.Fatalf("Rewrite must work on a failed log (it is the recovery path): %v", err)
	}
	if a.Err() != nil || a.Health() != nil {
		t.Fatalf("log still unhealthy after a good rewrite: %v / %v", a.Err(), a.Health())
	}
	if err := a.Append(time.Time{}, args("SET", "next", "3")); err != nil {
		t.Fatalf("Append after recovery = %v", err)
	}

	// The new file contains the snapshot (including the write that had failed
	// to log) plus the new command.
	keys := map[string]bool{}
	for _, c := range readLog(t, path) {
		if c[0] == "SET" {
			keys[c[1]] = true
		}
	}
	for _, k := range []string{"ok", "unlogged", "next"} {
		if !keys[k] {
			t.Errorf("recovered log is missing %q: %v", k, keys)
		}
	}
}

func TestAppendAfterCloseReturnsAnError(t *testing.T) {
	a := openAOF(t, logPath(t), FsyncNo)
	a.Close()
	if err := a.Append(time.Time{}, args("SET", "late", "x")); !errors.Is(err, errClosed) {
		t.Fatalf("Append after Close = %v, want errClosed (so a late write is never acknowledged)", err)
	}
	if !errors.Is(a.Health(), errClosed) {
		t.Fatalf("Health after Close = %v, want errClosed", a.Health())
	}
}

func TestFsyncAlwaysFailureIsReported(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncAlways)
	// A pipe-like failure on sync: close the descriptor under the AOF so both
	// the flush and the fsync fail.
	a.mu.Lock()
	a.f.Close()
	a.mu.Unlock()
	if err := a.Append(time.Time{}, args("SET", "k", "v")); err == nil {
		t.Fatal("a failed write under appendfsync=always must be reported")
	}
}

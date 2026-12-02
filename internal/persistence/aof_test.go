package persistence

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
)

// ---------- helpers shared by the tests in this package ----------

// args builds a command from plain strings.
func args(parts ...string) [][]byte {
	out := make([][]byte, len(parts))
	for i, p := range parts {
		out[i] = []byte(p)
	}
	return out
}

// logPath returns a fresh log file path inside a per-test temporary directory
// (Go deletes it when the test ends).
func logPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "appendonly.aof")
}

// openAOF opens an AOF and closes it when the test ends.
func openAOF(t *testing.T, path string, policy FsyncPolicy) *AOF {
	t.Helper()
	a, err := Open(Options{Path: path, Fsync: policy})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// readLog parses the log file into commands (as strings) with the same RESP
// reader the server uses, so it also proves the file is valid RESP.
func readLog(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer f.Close()

	rd := resp.NewReader(f)
	var out [][]string
	for {
		v, err := rd.ReadValue()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("log is not valid RESP: %v", err)
		}
		items, err := v.ToBulkArray()
		if err != nil {
			t.Fatalf("log entry is not a command: %v", err)
		}
		cmd := make([]string, len(items))
		for i, it := range items {
			cmd[i] = string(it)
		}
		out = append(out, cmd)
	}
}

// ---------- tests ----------

func TestOpenValidatesOptions(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		opts Options
	}{
		{"no path", Options{Fsync: FsyncNo}},
		{"no policy", Options{Path: filepath.Join(dir, "a.aof")}},
		{"policy out of range", Options{Path: filepath.Join(dir, "a.aof"), Fsync: FsyncPolicy(9)}},
		{"missing directory", Options{Path: filepath.Join(dir, "no-such-dir", "a.aof"), Fsync: FsyncNo}},
	}
	for _, tc := range tests {
		if a, err := Open(tc.opts); err == nil {
			a.Close()
			t.Errorf("%s: Open must fail", tc.name)
		}
	}
}

func TestAppendWritesRESPImmediately(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)

	a.Append(time.Time{}, args("SET", "k", "v"))

	// No Close and no Sync: the bytes must already be in the file, so that a
	// crash of the server process right now would not lose the command.
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n"
	if string(got) != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

func TestAppendIsBinarySafe(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)

	tricky := []byte("line1\r\nline2\x00\xff*3\r\n$1\r\n")
	a.Append(time.Time{}, [][]byte{[]byte("SET"), []byte("k"), tricky, {}}) // includes an empty argument
	a.Close()

	got := readLog(t, path)
	want := [][]string{{"SET", "k", string(tricky), ""}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReopenAppendsInsteadOfTruncating(t *testing.T) {
	path := logPath(t)

	a := openAOF(t, path, FsyncNo)
	a.Append(time.Time{}, args("SET", "a", "1"))
	a.Close()

	b := openAOF(t, path, FsyncNo)
	b.Append(time.Time{}, args("SET", "b", "2"))
	b.Close()

	want := [][]string{{"SET", "a", "1"}, {"SET", "b", "2"}}
	if got := readLog(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFsyncAlwaysSyncsEveryAppend(t *testing.T) {
	a := openAOF(t, logPath(t), FsyncAlways)
	a.Append(time.Time{}, args("SET", "k", "v"))

	a.mu.Lock()
	dirty := a.dirty
	a.mu.Unlock()
	if dirty {
		t.Fatal("with FsyncAlways nothing may be left unsynced after Append")
	}
}

func TestFsyncEverySecDefersTheSync(t *testing.T) {
	// A huge interval: the background syncer cannot interfere with the check.
	a, err := Open(Options{Path: logPath(t), Fsync: FsyncEverySec, SyncInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	a.Append(time.Time{}, args("SET", "k", "v"))
	a.mu.Lock()
	dirty := a.dirty
	a.mu.Unlock()
	if !dirty {
		t.Fatal("with FsyncEverySec the data must be waiting for the next sync")
	}

	if err := a.Sync(); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	dirty = a.dirty
	a.mu.Unlock()
	if dirty {
		t.Fatal("Sync must clear the dirty flag")
	}
}

func TestBackgroundSyncerRuns(t *testing.T) {
	a, err := Open(Options{Path: logPath(t), Fsync: FsyncEverySec, SyncInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	a.Append(time.Time{}, args("SET", "k", "v"))
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.mu.Lock()
		dirty := a.dirty
		a.mu.Unlock()
		if !dirty {
			return // the background goroutine synced it
		}
		if time.Now().After(deadline) {
			t.Fatal("the background syncer never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCloseIsIdempotentAndStopsAppends(t *testing.T) {
	path := logPath(t)
	a, err := Open(Options{Path: path, Fsync: FsyncEverySec})
	if err != nil {
		t.Fatal(err)
	}
	a.Append(time.Time{}, args("SET", "k", "v"))

	if err := a.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close must be a harmless no-op, got %v", err)
	}

	a.Append(time.Time{}, args("SET", "late", "x")) // must not panic and must not write
	if err := a.Sync(); !errors.Is(err, errClosed) {
		t.Errorf("Sync after Close = %v, want errClosed", err)
	}
	if got := readLog(t, path); len(got) != 1 {
		t.Fatalf("log has %d commands, want 1 (the late append must be dropped)", len(got))
	}
}

func TestAppendFailureIsRecorded(t *testing.T) {
	a := openAOF(t, logPath(t), FsyncNo)
	a.mu.Lock()
	a.f.Close() // sabotage: the next write has nowhere to go
	a.mu.Unlock()

	a.Append(time.Time{}, args("SET", "k", "v"))
	if a.Err() == nil {
		t.Fatal("a failed write must be reported by Err()")
	}
}

// Many goroutines appending at once must produce a log where every command is
// intact (no interleaved bytes) and none is missing. Run with -race.
func TestConcurrentAppend(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)

	const workers, each = 8, 100
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				a.Append(time.Time{}, args("SET", fmt.Sprintf("k%d-%d", w, i), "value"))
			}
		}(w)
	}
	wg.Wait()
	a.Close()

	log := readLog(t, path)
	if len(log) != workers*each {
		t.Fatalf("log has %d commands, want %d", len(log), workers*each)
	}
	seen := map[string]bool{}
	for _, c := range log {
		if len(c) != 3 || c[0] != "SET" || c[2] != "value" {
			t.Fatalf("damaged entry: %q", c)
		}
		seen[c[1]] = true
	}
	if len(seen) != workers*each {
		t.Fatalf("only %d distinct keys, want %d", len(seen), workers*each)
	}
}

func TestPathAccessor(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	if a.Path() != path {
		t.Errorf("Path() = %q", a.Path())
	}
	if !bytes.Equal([]byte(a.Path()), []byte(path)) {
		t.Error("Path mismatch")
	}
}

// ---------- timestamp markers ----------

func TestAppendWritesATimeMarkerWhenTheMillisecondChanges(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	base := time.UnixMilli(1_700_000_000_000)

	a.Append(base, args("SET", "a", "1"))
	a.Append(base.Add(300*time.Microsecond), args("SET", "b", "2")) // same millisecond: no new marker
	a.Append(base.Add(5*time.Millisecond), args("SET", "c", "3"))
	a.Append(base.Add(5*time.Millisecond), args("SET", "d", "4")) // same again
	a.Close()

	want := [][]string{
		{"AOFTIME", "1700000000000"}, {"SET", "a", "1"}, {"SET", "b", "2"},
		{"AOFTIME", "1700000000005"}, {"SET", "c", "3"}, {"SET", "d", "4"},
	}
	if got := readLog(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

func TestZeroTimeWritesNoMarker(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	a.Append(time.Time{}, args("SET", "a", "1"))
	a.Close()
	if got := readLog(t, path); !reflect.DeepEqual(got, [][]string{{"SET", "a", "1"}}) {
		t.Fatalf("got %v", got)
	}
}

// A reopened log starts with no marker, so the first command after a restart
// writes one even if the time looks "the same".
func TestMarkerIsWrittenAgainAfterReopen(t *testing.T) {
	path := logPath(t)
	at := time.UnixMilli(1_700_000_000_000)
	for i := 0; i < 2; i++ {
		a := openAOF(t, path, FsyncNo)
		a.Append(at, args("SET", "k", "v"))
		a.Close()
	}
	got := readLog(t, path)
	if len(got) != 4 || got[0][0] != "AOFTIME" || got[2][0] != "AOFTIME" {
		t.Fatalf("got %v", got)
	}
}

func TestParseTimeMarker(t *testing.T) {
	if tm, ok := ParseTimeMarker(args("AOFTIME", "1700000000123")); !ok || tm.UnixMilli() != 1700000000123 {
		t.Errorf("valid marker: %v, %v", tm, ok)
	}
	if _, ok := ParseTimeMarker(args("aoftime", "5")); !ok {
		t.Error("the name is case-insensitive")
	}
	for _, bad := range [][]string{
		{"AOFTIME"}, {"AOFTIME", "x"}, {"AOFTIME", "1", "2"}, {"SET", "a"}, {},
	} {
		if _, ok := ParseTimeMarker(args(bad...)); ok {
			t.Errorf("%q must not parse as a marker", bad)
		}
	}
}

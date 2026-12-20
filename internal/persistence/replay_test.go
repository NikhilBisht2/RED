package persistence

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// writeLog writes commands to path, RESP encoded, using the real AOF so the
// test input has exactly the format the server produces.
func writeLog(t *testing.T, path string, cmds ...[]string) {
	t.Helper()
	a, err := Open(Options{Path: path, Fsync: FsyncNo})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		a.Append(time.Time{}, args(c...))
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

// collect replays path and returns the commands exec saw.
func collect(t *testing.T, path string) ([][]string, Stats, error) {
	t.Helper()
	var got [][]string
	st, err := Replay(path, func(a [][]byte) {
		cmd := make([]string, len(a))
		for i, x := range a {
			cmd[i] = string(x)
		}
		got = append(got, cmd)
	})
	return got, st, err
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestReplayMissingFileIsAFreshStart(t *testing.T) {
	got, st, err := collect(t, logPath(t))
	if err != nil || len(got) != 0 || st != (Stats{}) {
		t.Fatalf("got %v, %+v, %v; want nothing, zero stats, nil", got, st, err)
	}
}

func TestReplayEmptyFile(t *testing.T) {
	path := logPath(t)
	os.WriteFile(path, nil, 0o644)
	got, st, err := collect(t, path)
	if err != nil || len(got) != 0 || st.Truncated {
		t.Fatalf("got %v, %+v, %v", got, st, err)
	}
}

func TestReplayInOrderAndBinarySafe(t *testing.T) {
	path := logPath(t)
	want := [][]string{
		{"SET", "a", "1"},
		{"RPUSH", "l", "x", "y\r\nz", ""},
		{"DEL", "a"},
		{"SET", "bin", "\x00\xff\r\n"},
	}
	writeLog(t, path, want...)

	got, st, err := collect(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if st.Commands != 4 || st.Truncated || st.ValidBytes != fileSize(t, path) {
		t.Fatalf("stats = %+v (file is %d bytes)", st, fileSize(t, path))
	}
}

// The heart of crash safety: whatever byte the file was cut at, Replay must
// recover every COMPLETE command, drop the fragment, and leave a file that
// replays cleanly. Every possible cut point of the last command is tried.
func TestReplayRepairsEveryTornTail(t *testing.T) {
	base := logPath(t)
	writeLog(t, base, []string{"SET", "a", "1"}, []string{"SET", "b", "2"})
	good, _ := os.ReadFile(base)

	writeLog(t, base+".last", []string{"SET", "third", "value"})
	last, _ := os.ReadFile(base + ".last")

	for cut := 1; cut < len(last); cut++ { // every proper prefix of the last command
		path := logPath(t)
		os.WriteFile(path, append(append([]byte{}, good...), last[:cut]...), 0o644)

		got, st, err := collect(t, path)
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		if len(got) != 2 {
			t.Fatalf("cut %d: recovered %d commands, want 2", cut, len(got))
		}
		if !st.Truncated || st.ValidBytes != int64(len(good)) || fileSize(t, path) != int64(len(good)) {
			t.Fatalf("cut %d: stats %+v, file size %d, want it cut back to %d", cut, st, fileSize(t, path), len(good))
		}

		// After the repair the file is clean: a second replay changes nothing.
		got2, st2, err := collect(t, path)
		if err != nil || len(got2) != 2 || st2.Truncated {
			t.Fatalf("cut %d: second replay %v %+v %v", cut, got2, st2, err)
		}
	}
}

func TestReplayCorruptionInTheMiddle(t *testing.T) {
	tests := map[string]string{
		"bad array length":       "*abc\r\n",
		"bulk where array wants": "$3\r\nabc\r\n",
		"integer top level":      ":5\r\n",
		"empty array":            "*0\r\n",
	}
	for name, junk := range tests {
		path := logPath(t)
		writeLog(t, path, []string{"SET", "a", "1"})
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(junk)
		f.WriteString("*1\r\n$4\r\nPING\r\n") // valid data AFTER the damage
		f.Close()
		before := fileSize(t, path)

		_, st, err := collect(t, path)
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v, want ErrCorrupt", name, err)
		}
		if st.Commands != 1 {
			t.Errorf("%s: replayed %d commands before the damage, want 1", name, st.Commands)
		}
		if fileSize(t, path) != before {
			t.Errorf("%s: a corrupt file must not be modified", name)
		}
	}
}

func TestReplayKeepsCompleteTransactions(t *testing.T) {
	path := logPath(t)
	cmds := [][]string{{"SET", "a", "1"}, {"MULTI"}, {"SET", "b", "2"}, {"INCR", "a"}, {"EXEC"}, {"SET", "c", "3"}}
	writeLog(t, path, cmds...)

	got, st, err := collect(t, path)
	if err != nil || len(got) != 6 || st.Truncated || st.DroppedTx {
		t.Fatalf("got %d commands, %+v, %v", len(got), st, err)
	}
}

// A crash in the middle of writing a transaction leaves MULTI without EXEC.
// If that block stayed in the file, commands appended after the restart would
// be swallowed by it on the next replay. It must be cut off.
func TestReplayDropsUnfinishedTransaction(t *testing.T) {
	path := logPath(t)
	writeLog(t, path, []string{"SET", "a", "1"})
	keep := fileSize(t, path)
	writeLog(t, path, []string{"MULTI"}, []string{"SET", "b", "2"}, []string{"SET", "c", "3"}) // no EXEC

	got, st, err := collect(t, path)
	if err != nil {
		t.Fatal(err)
	}
	// exec was called for the block's commands (the registry queues them and
	// never runs them), but the file itself must be repaired.
	if len(got) != 4 {
		t.Fatalf("exec saw %d commands", len(got))
	}
	if !st.DroppedTx || !st.Truncated || st.ValidBytes != keep || fileSize(t, path) != keep {
		t.Fatalf("stats %+v, file size %d, want cut back to %d", st, fileSize(t, path), keep)
	}
	if again, _, _ := collect(t, path); len(again) != 1 || !strings.EqualFold(again[0][0], "set") {
		t.Fatalf("after repair the file should hold just the first SET: %v", again)
	}
}

func TestReplayUnfinishedTransactionWithTornTail(t *testing.T) {
	path := logPath(t)
	writeLog(t, path, []string{"SET", "a", "1"})
	keep := fileSize(t, path)
	writeLog(t, path, []string{"MULTI"}, []string{"SET", "b", "2"})
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("*3\r\n$3\r\nSET\r\n$1\r") // torn
	f.Close()

	_, st, err := collect(t, path)
	if err != nil || fileSize(t, path) != keep || !st.DroppedTx {
		t.Fatalf("stats %+v, size %d, err %v", st, fileSize(t, path), err)
	}
}

func TestReplayUnreadablePath(t *testing.T) {
	// A directory cannot be replayed as a log: the error must surface.
	if _, err := Replay(t.TempDir(), func([][]byte) {}); err == nil {
		t.Fatal("replaying a directory must fail")
	}
}

// Markers are handed to exec (so the engine can move its clock) but are not
// commands: they are not counted.
func TestReplayPassesMarkersButDoesNotCountThem(t *testing.T) {
	path := logPath(t)
	a, err := Open(Options{Path: path, Fsync: FsyncNo})
	if err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(1_700_000_000_000)
	a.Append(at, args("SET", "a", "1"))
	a.Append(at.Add(time.Second), args("SET", "b", "2"))
	a.Close()

	got, st, err := collect(t, path)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"AOFTIME", "1700000000000"}, {"SET", "a", "1"},
		{"AOFTIME", "1700000001000"}, {"SET", "b", "2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("exec saw %v", got)
	}
	if st.Commands != 2 || st.ValidBytes != fileSize(t, path) {
		t.Fatalf("stats %+v", st)
	}
}

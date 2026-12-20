package persistence

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"

	"red/internal/ds"
	"red/internal/store"
)

// snapshotStrings runs Snapshot and returns the commands as strings, sorted so
// the comparison does not depend on the store's random key order.
func snapshotStrings(st store.Store) [][]string {
	var out [][]string
	for _, c := range Snapshot(st) {
		cmd := make([]string, len(c))
		for i, a := range c {
			cmd[i] = string(a)
		}
		out = append(out, cmd)
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]) < fmt.Sprint(out[j]) })
	return out
}

func TestSnapshotEveryKind(t *testing.T) {
	st := store.NewMemory()
	deadline := time.Now().Add(time.Hour)
	ms := strconv.FormatInt(deadline.UnixMilli(), 10)

	st.Set("str", store.NewString([]byte("hello")), time.Time{})
	st.Set("strttl", store.NewString([]byte("v")), deadline)

	l := ds.NewList()
	l.PushBack([]byte("a"))
	l.PushBack([]byte("b"))
	st.Set("list", store.NewList(l), time.Time{})

	l2 := ds.NewList()
	l2.PushBack([]byte("x"))
	st.Set("listttl", store.NewList(l2), deadline)

	h := ds.NewHash()
	h.Set("b", []byte("2"))
	h.Set("a", []byte("1"))
	st.Set("hash", store.NewHash(h), time.Time{})

	z := ds.NewZSet()
	z.Add("m2", 2.5)
	z.Add("m1", -1)
	z.Add("inf", math.Inf(1))
	st.Set("zset", store.NewZSet(z), time.Time{})

	got := snapshotStrings(st)
	want := [][]string{
		{"HSET", "hash", "a", "1", "b", "2"}, // fields sorted
		{"PEXPIREAT", "listttl", ms},
		{"RPUSH", "list", "a", "b"},
		{"RPUSH", "listttl", "x"},
		{"SET", "str", "hello"},
		{"SET", "strttl", "v", "PXAT", ms}, // a string carries its deadline in SET
		{"ZADD", "zset", "-1", "m1", "2.5", "m2", "inf", "inf"},
	}
	sort.Slice(want, func(i, j int) bool { return fmt.Sprint(want[i]) < fmt.Sprint(want[j]) })
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot:\n got  %q\n want %q", got, want)
	}
}

func TestSnapshotSkipsExpiredKeys(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	st := store.NewMemoryWithClock(func() time.Time { return now })
	st.Set("dead", store.NewString([]byte("x")), now.Add(-time.Second))
	st.Set("alive", store.NewString([]byte("y")), time.Time{})

	got := snapshotStrings(st)
	if !reflect.DeepEqual(got, [][]string{{"SET", "alive", "y"}}) {
		t.Fatalf("snapshot %q must not contain the expired key", got)
	}
}

// Big collections are split into several commands so no single log entry (or
// replayed command) is enormous.
func TestSnapshotChunksLargeCollections(t *testing.T) {
	st := store.NewMemory()

	l := ds.NewList()
	for i := 0; i < 150; i++ {
		l.PushBack([]byte(strconv.Itoa(i)))
	}
	st.Set("l", store.NewList(l), time.Time{})

	h := ds.NewHash()
	for i := 0; i < 130; i++ {
		h.Set(fmt.Sprintf("f%03d", i), []byte("v"))
	}
	st.Set("h", store.NewHash(h), time.Time{})

	z := ds.NewZSet()
	for i := 0; i < 100; i++ {
		z.Add(fmt.Sprintf("m%03d", i), float64(i))
	}
	st.Set("z", store.NewZSet(z), time.Time{})

	byName := map[string][]int{} // command name -> number of values in each command
	for _, c := range Snapshot(st) {
		name := string(c[0])
		switch name {
		case "RPUSH":
			byName[name] = append(byName[name], len(c)-2)
		case "HSET", "ZADD":
			byName[name] = append(byName[name], (len(c)-2)/2) // pairs
		}
	}
	for name, want := range map[string][]int{
		"RPUSH": {64, 64, 22},
		"HSET":  {64, 64, 2},
		"ZADD":  {64, 36},
	} {
		if !reflect.DeepEqual(byName[name], want) {
			t.Errorf("%s chunks = %v, want %v", name, byName[name], want)
		}
	}
}

func TestFormatFloatRoundTrips(t *testing.T) {
	for _, f := range []float64{0, 1, -1, 0.1, 1.0 / 3, 1e-9, 1e21, math.MaxFloat64, math.SmallestNonzeroFloat64, -123456.789} {
		back, err := strconv.ParseFloat(formatFloat(f), 64)
		if err != nil || back != f {
			t.Errorf("formatFloat(%v) = %q does not read back exactly (%v, %v)", f, formatFloat(f), back, err)
		}
	}
	if formatFloat(math.Inf(1)) != "inf" || formatFloat(math.Inf(-1)) != "-inf" {
		t.Error("infinities must print as inf / -inf")
	}
}

// ---------- AOF.Rewrite ----------

func TestRewriteReplacesTheLog(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)

	// A long history for one counter...
	a.Append(time.Time{}, args("SET", "n", "0"))
	for i := 0; i < 200; i++ {
		a.Append(time.Time{}, args("INCR", "n"))
	}
	st := store.NewMemory()
	st.Set("n", store.NewString([]byte("200")), time.Time{}) // ...whose current value is 200
	before := fileSize(t, path)

	if err := a.Rewrite(st); err != nil {
		t.Fatal(err)
	}

	if got := readLog(t, path); !reflect.DeepEqual(got, [][]string{{"SET", "n", "200"}}) {
		t.Fatalf("rewritten log = %v", got)
	}
	if after := fileSize(t, path); after >= before/10 {
		t.Fatalf("the log did not shrink: %d -> %d bytes", before, after)
	}
	if _, err := os.Stat(path + ".rewrite.tmp"); !os.IsNotExist(err) {
		t.Fatal("the temporary file must be gone after a rewrite")
	}
}

// After a rewrite the AOF must keep appending, to the NEW file.
func TestAppendWorksAfterRewrite(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncAlways)
	a.Append(time.Time{}, args("SET", "old", "1"))

	st := store.NewMemory()
	st.Set("kept", store.NewString([]byte("v")), time.Time{})
	if err := a.Rewrite(st); err != nil {
		t.Fatal(err)
	}
	a.Append(time.Time{}, args("SET", "after", "2"))
	a.Close()

	want := [][]string{{"SET", "kept", "v"}, {"SET", "after", "2"}}
	if got := readLog(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRewriteTwice(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	st := store.NewMemory()
	st.Set("k", store.NewString([]byte("v")), time.Time{})
	for i := 0; i < 3; i++ {
		if err := a.Rewrite(st); err != nil {
			t.Fatalf("rewrite %d: %v", i, err)
		}
	}
	if got := readLog(t, path); len(got) != 1 {
		t.Fatalf("log = %v", got)
	}
}

func TestRewriteOfAnEmptyStoreEmptiesTheLog(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncNo)
	a.Append(time.Time{}, args("SET", "k", "v"))
	if err := a.Rewrite(store.NewMemory()); err != nil {
		t.Fatal(err)
	}
	if fileSize(t, path) != 0 {
		t.Fatalf("the log of an empty database must be empty, has %d bytes", fileSize(t, path))
	}
}

func TestRewriteOnClosedAOF(t *testing.T) {
	a := openAOF(t, logPath(t), FsyncNo)
	a.Close()
	if err := a.Rewrite(store.NewMemory()); err == nil {
		t.Fatal("Rewrite on a closed AOF must fail")
	}
}

// If the new log cannot be written, the old one must survive untouched and the
// AOF must keep working.
func TestRewriteFailureKeepsTheOldLog(t *testing.T) {
	path := logPath(t)
	a := openAOF(t, path, FsyncAlways)
	a.Append(time.Time{}, args("SET", "keep", "me"))

	// Sabotage: a DIRECTORY sits where the temporary file must be created.
	if err := os.Mkdir(path+".rewrite.tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.Rewrite(store.NewMemory()); err == nil {
		t.Fatal("Rewrite must report that it could not create its temporary file")
	}

	a.Append(time.Time{}, args("SET", "still", "works"))
	want := [][]string{{"SET", "keep", "me"}, {"SET", "still", "works"}}
	if got := readLog(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("log after a failed rewrite = %v, want %v", got, want)
	}
}

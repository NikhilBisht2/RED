package persistence

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkAppend shows what durability costs. The three policies write the
// same data; they differ only in how often the file is forced to disk.
//
// Run:  go test -bench=Append -benchmem ./internal/persistence
//
// FsyncAlways is limited by your disk (often 100s of microseconds to ms per
// command); everysec and no are limited by the write() call.
func BenchmarkAppend(b *testing.B) {
	for _, policy := range []FsyncPolicy{FsyncNo, FsyncEverySec, FsyncAlways} {
		b.Run(policy.String(), func(b *testing.B) {
			a, err := Open(Options{Path: b.TempDir() + "/bench.aof", Fsync: policy})
			if err != nil {
				b.Fatal(err)
			}
			defer a.Close()
			cmd := args("SET", "key", "value")
			now := time.Now()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				a.Append(now, cmd)
			}
		})
	}
}

// BenchmarkReplay measures startup time: how fast a log is loaded back.
func BenchmarkReplay(b *testing.B) {
	path := b.TempDir() + "/replay.aof"
	a, err := Open(Options{Path: path, Fsync: FsyncNo})
	if err != nil {
		b.Fatal(err)
	}
	const commands = 100000
	for i := 0; i < commands; i++ {
		a.Append(time.Time{}, args("SET", fmt.Sprintf("key:%d", i), "value"))
	}
	a.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n := 0
		if _, err := Replay(path, func([][]byte) { n++ }); err != nil || n != commands {
			b.Fatalf("replayed %d, err %v", n, err)
		}
	}
	b.ReportMetric(float64(commands)/b.Elapsed().Seconds()*float64(b.N), "cmds/s")
}

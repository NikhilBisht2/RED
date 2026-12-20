package command

import (
	"fmt"
	"testing"

	"red/internal/server"
	"red/internal/store"
)

// These benchmarks measure the command layer WITHOUT the network: parsing is
// already done, so the numbers are the cost of looking the command up, running
// it against the store and building the reply. They answer "how fast is the
// engine?", while redis-benchmark (see BENCHMARKS.md) answers "how fast is the
// whole server over TCP?".
//
// Run:  go test -bench=Execute -benchmem ./internal/command
//
// b.RunParallel runs the body on GOMAXPROCS goroutines at once, like many
// clients hitting the server together.

// bytesOf converts a command to the [][]byte the registry expects.
func bytesOf(parts ...string) [][]byte { return byteArgs(parts...) }

// benchExecute runs fn's command in parallel. keyOf spreads the work over
// many keys so goroutines do not all fight over the same one.
func benchExecute(b *testing.B, prepare func(r *Registry), build func(i int) [][]byte) {
	r := NewRegistry(store.NewMemory())
	if prepare != nil {
		prepare(r)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		s := &server.Session{ID: 1}
		i := 0
		for pb.Next() {
			r.Execute(build(i), s)
			i++
		}
	})
}

func BenchmarkExecuteSet(b *testing.B) {
	benchExecute(b, nil, func(i int) [][]byte { return bytesOf("SET", fmt.Sprintf("key:%d", i%10000), "value") })
}

func BenchmarkExecuteGet(b *testing.B) {
	benchExecute(b, func(r *Registry) {
		for i := 0; i < 10000; i++ {
			r.Execute(bytesOf("SET", fmt.Sprintf("key:%d", i), "value"), &server.Session{})
		}
	}, func(i int) [][]byte { return bytesOf("GET", fmt.Sprintf("key:%d", i%10000)) })
}

func BenchmarkExecuteIncr(b *testing.B) {
	benchExecute(b, nil, func(i int) [][]byte { return bytesOf("INCR", fmt.Sprintf("counter:%d", i%100)) })
}

func BenchmarkExecuteRPush(b *testing.B) {
	benchExecute(b, nil, func(i int) [][]byte { return bytesOf("RPUSH", fmt.Sprintf("list:%d", i%100), "item") })
}

func BenchmarkExecuteHSet(b *testing.B) {
	benchExecute(b, nil, func(i int) [][]byte {
		return bytesOf("HSET", fmt.Sprintf("hash:%d", i%100), fmt.Sprintf("f%d", i%50), "v")
	})
}

func BenchmarkExecuteZAdd(b *testing.B) {
	benchExecute(b, nil, func(i int) [][]byte {
		return bytesOf("ZADD", "leaderboard", fmt.Sprint(i%100000), fmt.Sprintf("player:%d", i%50000))
	})
}

// ZRANK on a 50,000 member set shows the skip list's O(log n) rank lookup.
func BenchmarkExecuteZRank(b *testing.B) {
	benchExecute(b, func(r *Registry) {
		for i := 0; i < 50000; i++ {
			r.Execute(bytesOf("ZADD", "leaderboard", fmt.Sprint(i), fmt.Sprintf("player:%d", i)), &server.Session{})
		}
	}, func(i int) [][]byte { return bytesOf("ZRANK", "leaderboard", fmt.Sprintf("player:%d", i%50000)) })
}

func BenchmarkExecutePublishNoSubscribers(b *testing.B) {
	benchExecute(b, nil, func(i int) [][]byte { return bytesOf("PUBLISH", "channel", "message") })
}

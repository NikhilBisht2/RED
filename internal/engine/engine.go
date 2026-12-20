// Package engine assembles the database: the store, the command registry and,
// when enabled, the append-only file, in the right ORDER.
//
// The order is the whole point of this package, and it is easy to get wrong:
//
//  1. build the store (empty);
//  2. REPLAY the log into it, through a registry that has NO write hook;
//  3. only then open the log for appending and build the real registry, whose
//     write hook appends to it.
//
// If the replaying registry had the hook, replaying the log would append the
// whole log to itself, doubling the file on every restart. If the log were
// opened before replay, a damaged tail could not be truncated (and Windows
// refuses to truncate an open file).
//
// # The replay clock
//
// While the log is replayed, the store must live on the log's OWN timeline, not
// on today's clock. Each logged command is preceded by a time marker (see
// persistence.AOF.Append); replay moves the clock to that time before running
// the command, so every "has this key expired yet?" question gets the same
// answer it got the first time. Before the first marker the clock sits at 1970,
// so the keys of a rewritten snapshot (which has no markers) are never judged
// expired while loading. When replay ends the clock switches to real time and
// whatever has expired since simply disappears.
//
// main.go calls Open, and tests call it too, so the same wiring that runs in
// production is what the tests exercise.
package engine

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"time"

	"red/internal/command"
	"red/internal/persistence"
	"red/internal/resp"
	"red/internal/server"
	"red/internal/store"
)

// Config describes the database to build.
type Config struct {
	// AOFPath is the append-only file. Empty disables persistence entirely.
	AOFPath string
	// Fsync is the AOF durability policy (ignored when AOFPath is empty).
	Fsync persistence.FsyncPolicy
	// Clock replaces time.Now. Tests inject a fake clock; nil means the real one.
	Clock func() time.Time
	// Logger receives startup messages. nil means slog.Default().
	Logger *slog.Logger
}

// replayClock is the clock the store uses. During replay it returns the time
// of the log entry being replayed; afterwards it returns real time.
type replayClock struct {
	replaying atomic.Bool
	ms        atomic.Int64 // unix milliseconds of the latest time marker
	real      func() time.Time
}

func (c *replayClock) Now() time.Time {
	if c.replaying.Load() {
		return time.UnixMilli(c.ms.Load())
	}
	return c.real()
}

// Engine is a running database. Close it when done.
type Engine struct {
	Store    *store.Memory
	Registry *command.Registry
	// AOF is nil when persistence is disabled.
	AOF *persistence.AOF
	// Replay describes what happened while loading the log at startup.
	Replay persistence.Stats
}

// Open builds the database, loading the append-only file if there is one.
func Open(cfg Config) (*Engine, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}

	// Every component reads time through rc, so switching it from "replaying"
	// to "real" changes the store and both registries at once.
	rc := &replayClock{real: clock}
	st := store.NewMemoryWithClock(rc.Now)
	e := &Engine{Store: st}
	opts := []command.Option{command.WithClock(rc.Now)}

	if cfg.AOFPath != "" {
		// Step 2: replay through a registry without the write hook.
		loader := command.NewRegistry(st, command.WithClock(rc.Now))
		rc.replaying.Store(true)
		// MULTI blocks in the log need a session to hold their queue; one
		// session for the whole replay is exactly right, as the log is one
		// long conversation with one client.
		sess := server.NewSession(0, "aof-replay")
		failed := 0
		stats, err := persistence.Replay(cfg.AOFPath, func(args [][]byte) {
			if t, ok := persistence.ParseTimeMarker(args); ok {
				rc.ms.Store(t.UnixMilli()) // move the replay clock; not a command
				return
			}
			if reply := loader.Execute(args, sess); reply.Typ == resp.TypeError {
				failed++
			}
		})
		rc.replaying.Store(false) // from now on: real time
		if err != nil {
			return nil, fmt.Errorf("engine: loading %s: %w", cfg.AOFPath, err)
		}
		e.Replay = stats
		log.Info("append-only file loaded",
			"path", cfg.AOFPath, "commands", stats.Commands, "keys", st.Len(),
			"repaired_tail", stats.Truncated, "dropped_unfinished_transaction", stats.DroppedTx)
		if failed > 0 {
			// Commands only reach the log after succeeding, so an error on
			// replay means the log and this program disagree about something.
			log.Warn("some logged commands failed during replay", "count", failed)
		}

		// Step 3: now open the log for writing and hook it up.
		aof, err := persistence.Open(persistence.Options{Path: cfg.AOFPath, Fsync: cfg.Fsync, Logger: log})
		if err != nil {
			return nil, fmt.Errorf("engine: %w", err)
		}
		e.AOF = aof
		opts = append(opts,
			command.WithWriteHook(aof.Append),
			command.WithPersistenceHealth(aof.Health),
			command.WithRewrite(func() error { return aof.Rewrite(st) }),
			// Report the real configuration, not hardcoded guesses.
			command.WithSettings(map[string]string{
				"appendonly":     "yes",
				"appendfsync":    cfg.Fsync.String(),
				"appendfilename": filepath.Base(cfg.AOFPath),
			}),
		)
	}

	e.Registry = command.NewRegistry(st, opts...)
	return e, nil
}

// Close flushes and closes the append-only file. Call it AFTER the server has
// stopped, so no write can arrive after the final sync.
func (e *Engine) Close() error {
	if e.AOF == nil {
		return nil
	}
	return e.AOF.Close()
}

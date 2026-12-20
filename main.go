// Command redisgo is a Redis-compatible in-memory database.
//
// main.go only WIRES the packages together. All behaviour lives in them:
//
//	store        holds the data and expires keys
//	ds           the list, hash and sorted set structures kept in the store
//	command      knows what SET, GET, INCR, LPUSH, ZADD, MULTI, SUBSCRIBE ... mean
//	pubsub       the message broker behind SUBSCRIBE / PUBLISH
//	persistence  the append-only file (AOF): replay, append, rewrite
//	engine       assembles store + AOF + commands in the right order
//	server       owns the network connections
//	resp         is the wire protocol (used by server and command)
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"red/internal/engine"
	"red/internal/persistence"
	"red/internal/server"
	"red/internal/store"
)

func main() {
	cfg := server.DefaultConfig()
	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "address to listen on (default is loopback only; use :6379 to accept remote clients, but note there is no auth or TLS)")
	flag.DurationVar(&cfg.IdleTimeout, "idle-timeout", 0, "disconnect idle clients after this long (0 = never)")
	flag.IntVar(&cfg.MaxClients, "max-clients", 0, "maximum simultaneous clients (0 = unlimited)")
	aofPath := flag.String("aof", "", "append-only file for persistence (empty = keep data in memory only)")
	fsync := flag.String("appendfsync", "everysec", "how often the AOF is forced to disk: always | everysec | no")
	flag.Parse()

	policy, err := persistence.ParseFsyncPolicy(*fsync)
	if err != nil {
		slog.Error("invalid -appendfsync", "err", err)
		os.Exit(2)
	}

	// Ctrl+C or SIGTERM cancels ctx. Everything below stops when it is cancelled.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 1. Build the database. With -aof this first REPLAYS the log, so the data
	// from the previous run is back before any client can connect.
	db, err := engine.Open(engine.Config{AOFPath: *aofPath, Fsync: policy})
	if err != nil {
		slog.Error("cannot start the database", "err", err)
		os.Exit(1)
	}

	// The background loop that deletes expired keys.
	go db.Store.RunExpiryLoop(ctx, store.DefaultExpiryInterval)

	// 2. The server hands every parsed command to the registry.
	srv, err := server.New(cfg, db.Registry)
	if err != nil {
		slog.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", cfg.Addr)

	select {
	case err := <-serveErr: // failed to start (for example the port is taken)
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	case <-ctx.Done():
	}

	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		// Some command handlers may still be running. A write they finish
		// after the log is closed is refused with an error reply (the log
		// reports "closed"), never acknowledged, but the shutdown was not
		// clean, so say so and exit non-zero.
		slog.Error("shutdown did not finish cleanly: connections were force-closed", "err", shutdownErr)
	}
	// Close the log LAST, after the server stopped accepting commands, so the
	// final flush + fsync covers every write that was ever acknowledged.
	if err := db.Close(); err != nil {
		slog.Error("closing the append-only file failed", "err", err)
		os.Exit(1)
	}
	if shutdownErr != nil {
		os.Exit(1)
	}
	slog.Info("bye")
}

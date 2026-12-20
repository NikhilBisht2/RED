package server

import (
	"errors"
	"log/slog"
	"time"
)

// Config holds every tunable setting of the server. Start from DefaultConfig()
// and change only what you need:
//
//	cfg := server.DefaultConfig()
//	cfg.Addr = ":7000"
type Config struct {
	// Addr is the TCP address to listen on, e.g. ":6379" (all interfaces) or
	// "127.0.0.1:6379" (this machine only). The default is loopback only: the
	// server has no authentication or TLS, so exposing it must be a deliberate
	// choice (-addr :6379).
	Addr string

	// IdleTimeout closes a client that sends nothing for this long.
	// 0 means never (Redis default). It also bounds how long ONE command may
	// take to arrive, because the deadline is armed before each read.
	IdleTimeout time.Duration

	// WriteTimeout is how long a single write to a client may block. It protects
	// the server from clients that connect, send commands, and never read the
	// replies (their TCP buffers would fill up and block our goroutine forever).
	// 0 disables the limit.
	//
	// Keep it generous. The old default of 100ms would disconnect healthy
	// clients on a slow link, during a GC pause, or under the race detector.
	WriteTimeout time.Duration

	// MaxClients caps simultaneous connections. Extra clients get
	// "-ERR max number of clients reached" and are disconnected. 0 = unlimited
	// (the default is 10000, the same as Redis).
	MaxClients int

	// Logger receives connection-level events. nil means slog.Default().
	Logger *slog.Logger
}

// DefaultConfig returns sensible defaults.
func DefaultConfig() Config {
	return Config{
		Addr:         "127.0.0.1:6379",
		IdleTimeout:  0,
		WriteTimeout: 10 * time.Second,
		MaxClients:   10000,
		Logger:       nil,
	}
}

// validate rejects values that make no sense. It runs once, in New, so a bad
// configuration fails at startup instead of misbehaving later.
func (c *Config) validate() error {
	switch {
	case c.Addr == "":
		return errors.New("server: address cannot be empty")
	case c.IdleTimeout < 0:
		return errors.New("server: idle timeout cannot be negative")
	case c.WriteTimeout < 0:
		return errors.New("server: write timeout cannot be negative")
	case c.MaxClients < 0:
		return errors.New("server: max clients cannot be negative")
	}
	return nil
}

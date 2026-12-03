package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
)

// ---------- test helpers ----------

// env is the fake "command layer" used by the tests. The handler understands:
//
//	PING            -> +PONG
//	ECHO x          -> bulk x
//	ID              -> integer: the session id
//	QUIT            -> +OK, then closes the connection
//	SLOW            -> blocks until release() is called, then +DONE
//	PANIC           -> panics
//	ZERO            -> returns an empty resp.Value (a handler bug)
//	anything else   -> -ERR unknown command
type env struct {
	entered chan struct{} // receives one value each time SLOW starts
	gate    chan struct{} // closed by release() to let SLOW calls finish
	once    sync.Once
}

func newEnv() *env {
	return &env{entered: make(chan struct{}, 16), gate: make(chan struct{})}
}

func (e *env) release() { e.once.Do(func() { close(e.gate) }) }

func (e *env) Execute(args [][]byte, s *Session) resp.Value {
	switch strings.ToUpper(string(args[0])) {
	case "PING":
		return resp.SimpleString("PONG")
	case "ECHO":
		if len(args) != 2 {
			return resp.Error("ERR wrong number of arguments for 'echo'")
		}
		return resp.Bulk(args[1])
	case "ID":
		return resp.Integer(int64(s.ID))
	case "QUIT":
		s.Close()
		return resp.SimpleString("OK")
	case "SLOW":
		e.entered <- struct{}{}
		<-e.gate
		return resp.SimpleString("DONE")
	case "PANIC":
		panic("boom (expected in this test)")
	case "ZERO":
		return resp.Value{}
	default:
		return resp.Error("ERR unknown command")
	}
}

// quietConfig keeps test output clean: server logs go nowhere.
func quietConfig() Config {
	cfg := DefaultConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return cfg
}

// startServer runs a server on a random free port. Cleanups run in reverse
// order: first release() (so a blocked SLOW handler can finish), then Shutdown.
func startServer(t *testing.T, cfg Config) (*Server, string, *env) {
	t.Helper()
	e := newEnv()
	s, err := New(cfg, e)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve(ln) }()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		s.Shutdown(ctx)
		select {
		case <-serveDone:
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return after Shutdown")
		}
	})
	t.Cleanup(e.release) // registered last, so it runs FIRST

	return s, ln.Addr().String(), e
}

// client is a tiny RESP client for tests.
type client struct {
	t    *testing.T
	conn net.Conn
	r    *resp.Reader
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &client{t: t, conn: conn, r: resp.NewReader(conn)}
}

// send writes raw bytes exactly as given (so tests can send malformed data).
func (c *client) send(raw string) {
	c.t.Helper()
	if _, err := c.conn.Write([]byte(raw)); err != nil {
		c.t.Fatalf("send: %v", err)
	}
}

// cmd builds a proper RESP command: cmd("ECHO", "hi") -> *2\r\n$4\r\nECHO\r\n$2\r\nhi\r\n
func cmd(args ...string) string {
	var b strings.Builder
	b.WriteString("*" + itoa(len(args)) + "\r\n")
	for _, a := range args {
		b.WriteString("$" + itoa(len(a)) + "\r\n" + a + "\r\n")
	}
	return b.String()
}

func itoa(n int) string { return strconv.Itoa(n) }

func (c *client) read() (resp.Value, error) {
	c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	return c.r.ReadValue()
}

func (c *client) expect(want resp.Value) {
	c.t.Helper()
	got, err := c.read()
	if err != nil {
		c.t.Fatalf("expected %+v, read failed: %v", want, err)
	}
	if !reflect.DeepEqual(got, want) {
		c.t.Fatalf("got %+v, want %+v", got, want)
	}
}

// expectClosed checks that the server hung up (EOF or reset, but NOT a timeout,
// which would mean the connection is still open).
func (c *client) expectClosed() {
	c.t.Helper()
	_, err := c.read()
	if err == nil {
		c.t.Fatal("expected the connection to be closed, but read succeeded")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		c.t.Fatal("expected the connection to be closed, but it is still open (read timed out)")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ---------- configuration / construction ----------

func TestConfigValidation(t *testing.T) {
	h := HandlerFunc(func([][]byte, *Session) resp.Value { return resp.SimpleString("OK") })
	bad := map[string]func(*Config){
		"empty address":    func(c *Config) { c.Addr = "" },
		"negative idle":    func(c *Config) { c.IdleTimeout = -1 },
		"negative write":   func(c *Config) { c.WriteTimeout = -1 },
		"negative clients": func(c *Config) { c.MaxClients = -1 },
	}
	for name, mutate := range bad {
		cfg := DefaultConfig()
		mutate(&cfg)
		if _, err := New(cfg, h); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := New(DefaultConfig(), nil); err == nil {
		t.Error("nil handler must be rejected")
	}
	if _, err := New(DefaultConfig(), h); err != nil {
		t.Errorf("default config must be valid: %v", err)
	}
	if DefaultConfig().WriteTimeout < time.Second {
		t.Error("default WriteTimeout is too small for real clients")
	}
}

// ---------- lifecycle: idle timeout, max clients, shutdown ----------

func TestIdleTimeoutClosesSilentClient(t *testing.T) {
	cfg := quietConfig()
	cfg.IdleTimeout = 50 * time.Millisecond
	s, addr, _ := startServer(t, cfg)

	c := dial(t, addr)
	waitFor(t, "connection registered", func() bool { return s.NumConns() == 1 })
	c.expectClosed()
	waitFor(t, "connection cleaned up", func() bool { return s.NumConns() == 0 })
}

func TestMaxClients(t *testing.T) {
	cfg := quietConfig()
	cfg.MaxClients = 2
	s, addr, _ := startServer(t, cfg)

	a, b := dial(t, addr), dial(t, addr)
	a.send(cmd("PING"))
	a.expect(resp.SimpleString("PONG"))
	b.send(cmd("PING"))
	b.expect(resp.SimpleString("PONG"))

	third := dial(t, addr)
	third.expect(resp.Error("ERR max number of clients reached"))
	third.expectClosed()

	// A slot frees up when a client leaves.
	a.conn.Close()
	waitFor(t, "slot freed", func() bool { return s.NumConns() == 1 })
	fourth := dial(t, addr)
	fourth.send(cmd("PING"))
	fourth.expect(resp.SimpleString("PONG"))
}

func TestSessionIDsAreUnique(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	a, b := dial(t, addr), dial(t, addr)
	a.send(cmd("ID"))
	b.send(cmd("ID"))
	va, _ := a.read()
	vb, _ := b.read()
	if va.Num == vb.Num || va.Num == 0 || vb.Num == 0 {
		t.Errorf("session ids must be unique and non-zero: %d, %d", va.Num, vb.Num)
	}
}

func TestShutdownClosesIdleClients(t *testing.T) {
	s, addr, _ := startServer(t, quietConfig()) // IdleTimeout 0: would block forever without the wake-up
	c := dial(t, addr)
	c.send(cmd("PING"))
	c.expect(resp.SimpleString("PONG"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("Shutdown of an idle server took %v", time.Since(start))
	}
	c.expectClosed()
	if s.NumConns() != 0 {
		t.Errorf("NumConns = %d after Shutdown", s.NumConns())
	}
}

// A command that is already running must finish and its reply must arrive.
func TestShutdownLetsInFlightCommandFinish(t *testing.T) {
	s, addr, e := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send(cmd("SLOW"))
	<-e.entered // the handler is now running

	result := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result <- s.Shutdown(ctx)
	}()

	select {
	case err := <-result:
		t.Fatalf("Shutdown returned (%v) while a command was still running", err)
	case <-time.After(150 * time.Millisecond):
	}

	e.release() // let the command finish
	c.expect(resp.SimpleString("DONE"))
	c.expectClosed()

	select {
	case err := <-result:
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after the command finished")
	}
}

// If a command never finishes, the context deadline forces the connection shut.
func TestShutdownTimeoutForcesClose(t *testing.T) {
	s, addr, e := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send(cmd("SLOW"))
	<-e.entered // stuck inside the handler, which is never released here

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := s.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
	}
	c.expectClosed()
}

// Shutdown before Serve used to leave the accept loop running forever.
func TestShutdownBeforeServe(t *testing.T) {
	s, err := New(quietConfig(), HandlerFunc(func([][]byte, *Session) resp.Value { return resp.SimpleString("OK") }))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve = %v, want nil", err)
		}
	case <-time.After(time.Second):
		ln.Close()
		t.Fatal("Serve kept running after Shutdown")
	}
	if _, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		t.Error("listener should be closed")
	}
}

func TestShutdownIsIdempotent(t *testing.T) {
	s, _, _ := startServer(t, quietConfig())
	for i := 0; i < 3; i++ {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

func TestListenAndServe(t *testing.T) {
	cfg := quietConfig()
	cfg.Addr = "127.0.0.1:0"
	s, err := New(cfg, newEnv())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe() }()
	waitFor(t, "listening", func() bool { return s.Addr() != nil })

	c := dial(t, s.Addr().String())
	c.send(cmd("PING"))
	c.expect(resp.SimpleString("PONG"))

	s.Shutdown(context.Background())
	if err := <-done; err != nil {
		t.Errorf("ListenAndServe = %v", err)
	}
}

func TestDefaultConfigIsSafe(t *testing.T) {
	cfg := DefaultConfig()
	// No authentication and no TLS: by default listen on this machine only.
	if !strings.HasPrefix(cfg.Addr, "127.0.0.1:") {
		t.Errorf("default Addr = %q, want a loopback address", cfg.Addr)
	}
	if cfg.MaxClients <= 0 {
		t.Errorf("default MaxClients = %d, want a finite limit", cfg.MaxClients)
	}
}

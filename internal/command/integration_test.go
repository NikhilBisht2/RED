package command

import (
	"context"
	"io"
	"log/slog"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"red/internal/resp"
	"red/internal/server"
	"red/internal/store"
)

// These tests wire the REAL pieces together exactly like main.go does:
//
//	TCP client -> server -> command.Registry -> store (+ expiry loop)
//
// and talk to it over a real socket, as redis-cli would.

type e2eClient struct {
	t    *testing.T
	conn net.Conn
	r    *resp.Reader
}

// startE2E runs a complete server on a random port and returns its address.
func startE2E(t *testing.T) string {
	t.Helper()
	st := store.NewMemory() // the REAL clock: these tests use real sleeps
	reg := NewRegistry(st)

	ctx, cancel := context.WithCancel(context.Background())
	go st.RunExpiryLoop(ctx, 10*time.Millisecond)

	cfg := server.DefaultConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := server.New(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)

	t.Cleanup(func() {
		cancel()
		shutdownCtx, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		srv.Shutdown(shutdownCtx)
	})
	return ln.Addr().String()
}

func dialE2E(t *testing.T, addr string) *e2eClient {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &e2eClient{t: t, conn: conn, r: resp.NewReader(conn)}
}

// do sends one command and returns the reply.
func (c *e2eClient) do(args ...string) resp.Value {
	c.t.Helper()
	var b strings.Builder
	b.WriteString("*" + strconv.Itoa(len(args)) + "\r\n")
	for _, a := range args {
		b.WriteString("$" + strconv.Itoa(len(a)) + "\r\n" + a + "\r\n")
	}
	if _, err := c.conn.Write([]byte(b.String())); err != nil {
		c.t.Fatal(err)
	}
	return c.read()
}

func (c *e2eClient) read() resp.Value {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	v, err := c.r.ReadValue()
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	return v
}

func TestEndToEndBasics(t *testing.T) {
	c := dialE2E(t, startE2E(t))

	wantReply(t, c.do("PING"), resp.SimpleString("PONG"))
	wantOK(t, c.do("SET", "name", "nikhil"))
	wantBulk(t, c.do("GET", "name"), "nikhil")
	wantInt(t, c.do("INCR", "visits"), 1)
	wantInt(t, c.do("INCR", "visits"), 2)
	wantInt(t, c.do("DEL", "name"), 1)
	wantNull(t, c.do("GET", "name"))
	wantErr(t, c.do("NOPE"), "ERR unknown command")
	wantErr(t, c.do("GET"), "ERR wrong number of arguments for 'get'")
	wantBulk(t, c.do("ECHO", "binary\r\nsafe\x00"), "binary\r\nsafe\x00")
}

// The active expiry loop must delete keys nobody touches, and lazy expiry must
// hide them in the meantime. Real clock, so this uses a short real wait.
func TestEndToEndExpiry(t *testing.T) {
	c := dialE2E(t, startE2E(t))

	wantOK(t, c.do("SET", "temp", "v", "PX", "60"))
	wantBulk(t, c.do("GET", "temp"), "v")
	wantInt(t, c.do("DBSIZE"), 1)

	time.Sleep(150 * time.Millisecond)
	wantNull(t, c.do("GET", "temp"))

	// DBSIZE only reaches 0 if the BACKGROUND loop removed the key (Len is
	// O(1) and counts unreaped keys). Give it a moment.
	deadline := time.Now().Add(time.Second)
	for {
		if v := c.do("DBSIZE"); v.Num == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the expiry loop never removed the expired key")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEndToEndQuit(t *testing.T) {
	c := dialE2E(t, startE2E(t))
	wantOK(t, c.do("QUIT"))
	c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.r.ReadValue(); err == nil {
		t.Fatal("the server should have closed the connection after QUIT")
	}
}

// Many commands in one write; the replies must come back complete and in order.
func TestEndToEndPipelining(t *testing.T) {
	c := dialE2E(t, startE2E(t))

	var batch strings.Builder
	const n = 500
	for i := 0; i < n; i++ {
		batch.WriteString("*2\r\n$4\r\nINCR\r\n$1\r\nc\r\n")
	}
	if _, err := c.conn.Write([]byte(batch.String())); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if got := c.read(); !reflect.DeepEqual(got, resp.Integer(int64(i))) {
			t.Fatalf("reply %d: got %s", i, show(got))
		}
	}
}

// Two clients share one database.
func TestEndToEndSharedState(t *testing.T) {
	addr := startE2E(t)
	a, b := dialE2E(t, addr), dialE2E(t, addr)
	wantOK(t, a.do("SET", "shared", "from-a"))
	wantBulk(t, b.do("GET", "shared"), "from-a")
	wantInt(t, b.do("APPEND", "shared", "+b"), 8) // "from-a" is 6 bytes, plus 2
	wantBulk(t, a.do("GET", "shared"), "from-a+b")
}

package server

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"red/internal/resp"
)

var pong = resp.SimpleString("PONG")

func TestPingRESPInlineAndBareLF(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	c.send(cmd("PING"))
	c.expect(pong)
	c.send("PING\r\n") // inline, like telnet
	c.expect(pong)
	c.send("PING\n") // bare LF, like `echo PING | nc`
	c.expect(pong)
}

func TestEchoIsBinarySafe(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	payload := "line1\r\nline2\x00\xff end"
	c.send(cmd("ECHO", payload))
	c.expect(resp.Bulk([]byte(payload)))
	c.send(cmd("ECHO", ""))
	c.expect(resp.Bulk([]byte{}))
}

func TestPipelining(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	const n = 1000
	c.send(strings.Repeat(cmd("PING"), n)) // ONE write, a thousand commands
	for i := 0; i < n; i++ {
		c.expect(pong)
	}

	// Replies must come back in order.
	var batch strings.Builder
	for i := 0; i < 50; i++ {
		batch.WriteString(cmd("ECHO", fmt.Sprint("msg-", i)))
	}
	c.send(batch.String())
	for i := 0; i < 50; i++ {
		c.expect(resp.Bulk([]byte(fmt.Sprint("msg-", i))))
	}
}

func TestFragmentedCommand(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	raw := cmd("ECHO", "fragmented")
	for i := 0; i < len(raw); i += 3 { // 3 bytes at a time
		end := i + 3
		if end > len(raw) {
			end = len(raw)
		}
		c.send(raw[i:end])
		time.Sleep(time.Millisecond)
	}
	c.expect(resp.Bulk([]byte("fragmented")))
}

// Bug A: a reply used to be stranded behind a blank line.
func TestBlankLinesNeitherReplyNorStrandReplies(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	c.send("PING\r\n\r\n")
	c.expect(pong) // must arrive even though a blank line follows it

	c.send("\r\n\r\n" + cmd("PING"))
	c.expect(pong) // blank lines produce no reply of their own

	c.send(cmd("ECHO", "next")) // if a blank line had produced a reply this would be out of step
	c.expect(resp.Bulk([]byte("next")))
}

// Bug B: the "-ERR Protocol error" reply used to be lost when more bytes were buffered.
func TestProtocolErrorGetsReplyThenClose(t *testing.T) {
	s, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	c.send("*abc\r\nand some more garbage behind it\r\n")
	v, err := c.read()
	if err != nil {
		t.Fatalf("the error reply never arrived: %v", err)
	}
	if v.Typ != resp.TypeError || !strings.HasPrefix(string(v.Bytes), "ERR Protocol error") {
		t.Fatalf("got %+v, want an ERR Protocol error reply", v)
	}
	c.expectClosed()
	waitFor(t, "cleanup", func() bool { return s.NumConns() == 0 })
}

func TestOversizedBulkIsRejected(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send("*1\r\n$999999999999\r\n")
	v, err := c.read()
	if err != nil || v.Typ != resp.TypeError {
		t.Fatalf("got %+v, %v", v, err)
	}
	c.expectClosed()
}

func TestNonCommandRequestKeepsConnection(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)

	c.send("+OK\r\n") // valid RESP, but not a command
	c.expect(resp.Error(errNotCommand))
	c.send(cmd("PING"))
	c.expect(pong) // the connection is still usable

	c.send("*2\r\n:1\r\n:2\r\n") // array, but not of bulk strings
	c.expect(resp.Error(errNotCommand))
	c.send(cmd("PING"))
	c.expect(pong)
}

func TestUnknownCommandKeepsConnection(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send(cmd("NOPE"))
	c.expect(resp.Error("ERR unknown command"))
	c.send(cmd("PING"))
	c.expect(pong)
}

func TestQuitRepliesThenCloses(t *testing.T) {
	s, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send(cmd("QUIT"))
	c.expect(resp.SimpleString("OK"))
	c.expectClosed()
	waitFor(t, "cleanup", func() bool { return s.NumConns() == 0 })
}

// Replies written earlier in the same batch must be flushed when we hang up.
func TestPipelinedRepliesSurviveQuit(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send(cmd("PING") + cmd("PING") + cmd("QUIT") + cmd("PING")) // the last PING must NOT run
	c.expect(pong)
	c.expect(pong)
	c.expect(resp.SimpleString("OK"))
	c.expectClosed()
}

func TestClientDisconnectMidCommandIsCleanedUp(t *testing.T) {
	s, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send("*2\r\n$4\r\nECHO\r\n$10\r\nabc") // promises 10 bytes, sends 3
	waitFor(t, "registered", func() bool { return s.NumConns() == 1 })
	c.conn.Close()
	waitFor(t, "cleanup after disconnect", func() bool { return s.NumConns() == 0 })
}

func TestPanickingHandlerOnlyKillsItsConnection(t *testing.T) {
	s, addr, _ := startServer(t, quietConfig())

	victim := dial(t, addr)
	victim.send(cmd("PANIC"))
	victim.expectClosed()
	waitFor(t, "cleanup", func() bool { return s.NumConns() == 0 })

	healthy := dial(t, addr) // the server is still alive
	healthy.send(cmd("PING"))
	healthy.expect(pong)
}

func TestEmptyReplyFromHandlerBecomesError(t *testing.T) {
	_, addr, _ := startServer(t, quietConfig())
	c := dial(t, addr)
	c.send(cmd("ZERO"))
	v, err := c.read()
	if err != nil || v.Typ != resp.TypeError {
		t.Fatalf("got %+v, %v; want an error reply", v, err)
	}
	c.send(cmd("PING")) // the connection survives
	c.expect(pong)
}

// Run with -race. Many clients at once, each verifying its own replies.
func TestManyConcurrentClients(t *testing.T) {
	s, addr, _ := startServer(t, quietConfig())

	const clients, rounds = 100, 100
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c := dial(t, addr)
			defer c.conn.Close() // leave, so the server can clean up
			for n := 0; n < rounds; n++ {
				msg := fmt.Sprintf("client-%d-msg-%d", id, n)
				c.send(cmd("ECHO", msg))
				got, err := c.read()
				if err != nil || string(got.Bytes) != msg {
					t.Errorf("client %d round %d: got %+v, %v", id, n, got, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	waitFor(t, "all clients gone", func() bool { return s.NumConns() == 0 })
}

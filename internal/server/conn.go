package server

import (
	"errors"
	"io"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"red/internal/resp"
)

// Error text sent when a request parses as RESP but is not a command.
const errNotCommand = "ERR Protocol error: expected array of bulk strings"

// handleConn serves ONE client until it disconnects, misbehaves, or the server
// shuts down. It runs in its own goroutine, started by Serve.
//
// The loop, in short:
//
//	read one value -> turn it into arguments -> Handler.Execute -> write the reply
//
// The two rules that make it correct and fast:
//
//  1. Replies are only WRITTEN into a buffer as commands run. They are FLUSHED
//     (one write syscall) when the loop is about to block waiting for more input,
//     i.e. when the read buffer is empty. A client that pipelines 100 commands
//     gets all 100 replies in one packet instead of 100.
//
//  2. Every exit path flushes once more (see the defer). So replies for
//     commands that already ran are never lost, even when we disconnect
//     because of a protocol error or a shutdown.
//
// A second goroutine, the "pusher", also writes to this client: it sends
// messages other goroutines queued with Session.Push (pub/sub deliveries). Two
// goroutines sharing one buffered writer would corrupt it, so every write and
// flush goes through wmu, a mutex that guards the writer and the dirty flag.
func (s *Server) handleConn(conn net.Conn, sess *Session) {
	reader := resp.NewReader(conn)
	writer := resp.NewWriter(conn)

	// wmu guards writer and dirty: the connection loop and the pusher
	// goroutine both write through them. The mutex is uncontended unless the
	// client is subscribed, so it costs next to nothing for normal clients.
	var wmu sync.Mutex

	// dirty is true while the writer holds replies that were not sent yet. It
	// lets flush skip the syscall and the deadline when there is nothing to send.
	dirty := false

	// armWrite sets the deadline for the next write. It is re-armed for every
	// write (not once per batch), because a long pipelined session that never
	// pauses would otherwise trip a deadline set minutes ago.
	armWrite := func() {
		if s.cfg.WriteTimeout > 0 {
			conn.SetWriteDeadline(time.Now().Add(s.cfg.WriteTimeout))
		}
	}
	// write appends a reply to the buffer. bufio sends it on its own if the
	// buffer fills up, which is why the deadline is armed here too.
	write := func(v resp.Value) error {
		wmu.Lock()
		defer wmu.Unlock()
		armWrite()
		dirty = true
		return writer.WriteValue(v)
	}
	flush := func() error {
		wmu.Lock()
		defer wmu.Unlock()
		if !dirty {
			return nil
		}
		armWrite()
		dirty = false
		return writer.Flush()
	}

	// The pusher: sends queued asynchronous messages to this client. It lives
	// exactly as long as the connection loop (see the defer below).
	stopPusher := make(chan struct{})
	var pusherDone sync.WaitGroup
	pusherDone.Add(1)
	go func() {
		defer pusherDone.Done()
		for {
			select {
			case v := <-sess.push:
				// A message must reach the client promptly, so flush at once.
				if write(v) != nil || flush() != nil {
					conn.Close() // wakes the loop, which then cleans up
					return
				}
			case <-stopPusher:
				return
			}
		}
	}()

	// Cleanup, whichever way we leave this function (return or panic).
	defer func() {
		// recover() only works directly inside a deferred function. A panic in
		// a handler would otherwise crash the whole server; here it only costs
		// this one client its connection.
		if r := recover(); r != nil {
			s.log.Error("panic in connection handler",
				"remote", sess.RemoteAddr, "panic", r, "stack", string(debug.Stack()))
		}
		// Stop the pusher BEFORE the final flush so nothing else touches the
		// writer, then let the handler release this client's resources.
		close(stopPusher)
		pusherDone.Wait()
		if sc, ok := s.handler.(SessionCloser); ok {
			sc.SessionClosed(sess)
		}
		_ = flush() // deliver replies of commands that already ran (best effort)
		conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		s.wg.Done()
	}()

	for {
		// (1) About to (possibly) block waiting for the client. If nothing is
		// buffered we cannot make progress without more input, so send what
		// we have first. This single check replaces "flush after every reply"
		// and also fixes a bug where a reply was stranded behind a blank line.
		if reader.Buffered() == 0 {
			if err := flush(); err != nil {
				s.log.Debug("write failed", "remote", sess.RemoteAddr, "err", err)
				return
			}
		}

		// (2) Check for shutdown and arm the idle deadline in ONE critical
		// section. Shutdown sets its "wake up now" deadlines under the same
		// mutex, so our deadline can never overwrite theirs and leave us
		// blocked forever (a lost wake-up).
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			return // the deferred flush still delivers pending replies
		}
		if s.cfg.IdleTimeout > 0 {
			conn.SetReadDeadline(time.Now().Add(s.cfg.IdleTimeout))
		}
		s.mu.Unlock()

		// (3) Read one complete value. This blocks until it has fully arrived.
		v, err := reader.ReadValue()
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				// The client closed the connection between two commands.
			case errors.Is(err, resp.ErrProtocol):
				// Malformed input: we no longer know where the next command
				// starts, so tell the client why and hang up. The deferred
				// flush delivers this message.
				msg := strings.TrimPrefix(err.Error(), resp.ErrProtocol.Error()+": ")
				_ = write(resp.Error("ERR Protocol error: " + msg))
				s.log.Debug("protocol error", "remote", sess.RemoteAddr, "err", err)
			case errors.Is(err, net.ErrClosed):
				// We closed the socket ourselves (forced shutdown).
			default:
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					// Either IdleTimeout elapsed, or Shutdown woke us up.
					s.log.Debug("read timeout", "remote", sess.RemoteAddr)
				} else {
					// io.ErrUnexpectedEOF (client vanished mid-command),
					// connection reset, and so on.
					s.log.Debug("connection read error", "remote", sess.RemoteAddr, "err", err)
				}
			}
			return
		}

		// (4) A command is an array of bulk strings. Anything else (say the
		// client sent "+OK\r\n") is a bad request, but the stream is still
		// in sync because the value parsed fine, so we answer and carry on.
		args, convErr := v.ToBulkArray()
		if convErr != nil {
			if err := write(resp.Error(errNotCommand)); err != nil {
				return
			}
			continue
		}

		// (5) A blank inline line gives zero arguments. Redis ignores those:
		// no reply at all.
		if len(args) == 0 {
			continue
		}

		// (6) Run the command and queue its reply.
		reply := s.handler.Execute(args, sess)

		// Some commands answer with several values (SUBSCRIBE a b c sends
		// three confirmations). They queued them on the session; send them
		// first, in order.
		extra := sess.takeReplies()
		for _, e := range extra {
			if err := write(e); err != nil {
				s.log.Debug("write failed", "remote", sess.RemoteAddr, "err", err)
				return
			}
		}
		if reply.Typ == 0 {
			if len(extra) > 0 {
				// Those queued replies WERE the answer; nothing more to send.
				if sess.closeAfterReply.Load() {
					return
				}
				continue
			}
			// A zero Value cannot be encoded; the writer would fail and the
			// client would be disconnected with no explanation. Answer instead.
			s.log.Error("handler returned an empty reply", "remote", sess.RemoteAddr, "command", string(args[0]))
			reply = resp.Error("ERR internal error: command produced no reply")
		}
		if err := write(reply); err != nil {
			s.log.Debug("write failed", "remote", sess.RemoteAddr, "err", err)
			return
		}

		// (7) QUIT and friends: the reply is queued, now hang up. The deferred
		// flush sends it.
		if sess.closeAfterReply.Load() {
			return
		}
	}
}

// Package server owns the network side of the database: it accepts TCP
// connections, runs one read -> execute -> reply loop per client, and shuts
// down cleanly.
//
// It deliberately knows nothing about Redis commands or storage. It only
// understands the resp package and the small Handler interface below, so it can
// be tested with a fake handler and wired to the real command registry later.
//
// File layout:
//
//	config.go  Config, defaults, validation
//	server.go  Handler, Session, Server: accept loop, tracking, Shutdown   (this file)
//	conn.go    the per-connection loop (read, execute, reply, flush)
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"red/internal/resp"
)

const (
	acceptBackoffMin   = 5 * time.Millisecond // first pause after a failed Accept
	acceptBackoffMax   = time.Second          // the pause never grows beyond this
	rejectWriteTimeout = time.Second          // max time to deliver "max clients" to a rejected client
	forceCloseGrace    = 500 * time.Millisecond
)

// Handler executes one parsed command and returns the reply to send.
//
// The server owns this interface (instead of importing the command package) so
// the dependency points one way: command -> server, never server -> command.
// main.go connects the two.
type Handler interface {
	Execute(args [][]byte, s *Session) resp.Value
}

// HandlerFunc lets an ordinary function act as a Handler, exactly like
// http.HandlerFunc. Handy for tests and for the temporary PING/ECHO handler.
type HandlerFunc func(args [][]byte, s *Session) resp.Value

// Execute calls f(args, s).
func (f HandlerFunc) Execute(args [][]byte, s *Session) resp.Value {
	return f(args, s)
}

// SessionCloser is an OPTIONAL interface for a Handler. When the handler also
// implements it, the server calls SessionClosed exactly once when a client's
// connection ends, however it ends (QUIT, disconnect, error, shutdown).
//
// It exists so the handler can release per-client resources it holds outside
// the Session, for example removing the client from pub/sub channels. The
// server checks for it with a type assertion, which is the usual Go way to add
// an optional capability to an interface without breaking existing
// implementations.
type SessionCloser interface {
	SessionClosed(s *Session)
}

// Server accepts connections and drives them. Create it with New.
type Server struct {
	cfg     Config
	handler Handler
	log     *slog.Logger

	// mu guards everything below it. The "closing" flag and the connection
	// set must change together (see Serve and Shutdown), which is why a single
	// mutex protects them both.
	mu       sync.Mutex
	listener net.Listener
	conns    map[net.Conn]*Session // every live connection
	closing  bool                  // set once by Shutdown, never cleared
	nextID   uint64

	// done is closed by Shutdown. It wakes the accept loop if it is sleeping
	// in its error back-off.
	done chan struct{}

	// wg counts running handleConn goroutines so Shutdown can wait for them.
	wg sync.WaitGroup
}

// New validates cfg and builds a server. Nothing listens until Serve or
// ListenAndServe is called.
func New(cfg Config, h Handler) (*Server, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if h == nil {
		return nil, errors.New("server: handler cannot be nil")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default() // resolved ONCE here, not on every connection
	}
	return &Server{
		cfg:     cfg,
		handler: h,
		log:     cfg.Logger,
		conns:   make(map[net.Conn]*Session),
		done:    make(chan struct{}),
	}, nil
}

// ListenAndServe listens on cfg.Addr and serves until Shutdown. It returns nil
// after a normal Shutdown.
func (s *Server) ListenAndServe() error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve runs the accept loop on ln and blocks until Shutdown (returns nil) or
// an unrecoverable error. Tests usually create the listener themselves on
// "127.0.0.1:0" (random free port) and read the address from ln.Addr().
//
// The accept loop, in short:
//  1. wait for a client;
//  2. register it (unless we are shutting down or the server is full);
//  3. start a goroutine for it;
//  4. repeat.
func (s *Server) Serve(ln net.Listener) error {
	// If Shutdown already ran (it can run before Serve even starts), do not
	// start accepting: close the listener we were given and return.
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		ln.Close()
		return nil
	}
	s.listener = ln
	s.mu.Unlock()

	backoff := acceptBackoffMin

	for {
		conn, err := ln.Accept()
		if err != nil {
			// Shutdown closes the listener on purpose; that is not an error.
			if s.isClosing() || errors.Is(err, net.ErrClosed) {
				return nil
			}

			// A transient failure (typically "too many open files"). Pause so
			// we do not spin at 100% CPU, doubling the pause up to a limit.
			// Sleeping on a select lets Shutdown interrupt the pause.
			s.log.Warn("accept failed", "err", err, "retry_in", backoff)
			select {
			case <-time.After(backoff):
			case <-s.done:
				return nil
			}
			backoff *= 2
			if backoff > acceptBackoffMax {
				backoff = acceptBackoffMax
			}
			continue
		}
		backoff = acceptBackoffMin // a successful accept resets the pause

		// Registering the connection and checking "closing" must happen in ONE
		// critical section. Otherwise a connection accepted while Shutdown runs
		// could be added AFTER Shutdown looked through the connection set, so
		// nobody would ever wake it up and Shutdown would wait for it forever.
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			conn.Close()
			return nil
		}
		if s.cfg.MaxClients > 0 && len(s.conns) >= s.cfg.MaxClients {
			s.mu.Unlock()
			s.reject(conn)
			continue
		}
		s.nextID++
		sess := NewSession(s.nextID, conn.RemoteAddr().String())
		sess.kill = func() { conn.Close() } // lets Push disconnect a client that cannot keep up
		s.conns[conn] = sess
		// wg.Add MUST come before "go": if it ran inside the goroutine,
		// Shutdown's wg.Wait could run first, see zero, and return too early.
		// Doing it under mu also guarantees no Add can race with Shutdown's Wait.
		s.wg.Add(1)
		s.mu.Unlock()

		go s.handleConn(conn, sess)
	}
}

// reject tells a client the server is full and hangs up. The write has a
// deadline so a hostile client cannot stall the accept loop.
func (s *Server) reject(conn net.Conn) {
	conn.SetWriteDeadline(time.Now().Add(rejectWriteTimeout))
	conn.Write([]byte("-ERR max number of clients reached\r\n"))
	conn.Close()
}

func (s *Server) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

// Addr returns the listening address, or nil if Serve has not started yet.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

// NumConns returns the number of currently connected clients.
func (s *Server) NumConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Shutdown stops the server gracefully:
//
//  1. stop accepting new clients;
//  2. wake every client that is idle in a read (a command that is currently
//     executing is allowed to finish and its reply is sent);
//  3. wait for all connection goroutines to finish;
//  4. if ctx expires first, force-close the remaining connections and
//     return ctx.Err().
//
// It is safe to call more than once.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if !s.closing {
		s.closing = true
		close(s.done)
		if s.listener != nil {
			s.listener.Close() // makes Accept return net.ErrClosed
		}
	}
	// A read deadline of "now" makes any goroutine blocked in Read return a
	// timeout immediately. handleConn re-checks "closing" and arms its own
	// deadline inside the same mutex, so it can never overwrite this one.
	now := time.Now()
	for conn := range s.conns {
		conn.SetReadDeadline(now)
	}
	s.mu.Unlock()

	// wg.Wait cannot be selected on directly, so wait in a helper goroutine.
	allDone := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(allDone)
	}()

	select {
	case <-allDone:
		return nil
	case <-ctx.Done():
		s.closeAllConns()
		// Closing a socket frees a goroutine blocked on it, but not one stuck
		// inside a handler. Wait only briefly, so a stuck handler can never
		// make Shutdown hang forever.
		select {
		case <-allDone:
		case <-time.After(forceCloseGrace):
		}
		return ctx.Err()
	}
}

func (s *Server) closeAllConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		conn.Close()
	}
}

package server

import (
	"sort"
	"sync/atomic"

	"red/internal/resp"
)

// pushQueueSize is how many asynchronous messages (pub/sub deliveries) may wait
// for ONE client. If a subscriber falls further behind than this, it is
// disconnected, exactly as real Redis does when a client's output buffer limit
// is exceeded. Without a bound, one stalled subscriber would make the server
// buffer messages forever and eat all memory.
const pushQueueSize = 1024

// Session is the per-client state handed to every command. It holds:
//
//   - the identity of the client (ID, RemoteAddr),
//   - the state of an open transaction (MULTI ... EXEC),
//   - the client's pub/sub subscriptions,
//   - the plumbing that lets OTHER goroutines send this client a message.
//
// # Who may touch what
//
// The connection goroutine (the one running handleConn) is the only one that
// runs commands for this client, so the transaction fields, the subscription
// sets and the queued replies need NO locking: nobody else reads or writes
// them. The only members other goroutines use are Push and the atomic close
// flag; both are safe for concurrent use.
//
// A Session must not be copied (it contains an atomic).
type Session struct {
	ID         uint64 // unique per connection, increasing
	RemoteAddr string // "ip:port" of the client

	// closeAfterReply is an atomic because Close() can be called from a
	// goroutine other than the connection loop (Push does, for a slow client).
	closeAfterReply atomic.Bool

	// ---- transaction state (MULTI / EXEC / DISCARD) ----

	// InMulti is true between MULTI and EXEC/DISCARD. While it is true, the
	// command layer queues commands instead of running them.
	InMulti bool
	// TxQueue holds the queued commands (each one is its full argument list).
	TxQueue [][][]byte
	// TxAborted is set when a command could not even be queued (unknown name,
	// wrong argument count). EXEC then refuses to run anything.
	TxAborted bool

	// ---- pub/sub subscriptions ----
	// The sets are created on first use. The Broker keeps its own index of who
	// is subscribed to what; these sets let a client list and remove ITS
	// subscriptions quickly and tell whether it is in "subscribed mode".
	channels map[string]struct{}
	patterns map[string]struct{}

	// replies are EXTRA replies queued by a command that must answer with more
	// than one value (SUBSCRIBE a b c answers three times). The connection loop
	// sends them right after the command returns. See QueueReply.
	replies []resp.Value

	// ---- asynchronous delivery ----

	// push is the queue of messages other goroutines want to send this client.
	// A writer goroutine owned by the connection drains it (see handleConn).
	push chan resp.Value
	// kill closes the network connection. Set by the server; nil in tests.
	kill func()
}

// NewSession creates a session with its asynchronous queue ready. The server
// uses it for every connection; tests that need to receive pushed messages
// without a network can call it too and read Outbox.
func NewSession(id uint64, remoteAddr string) *Session {
	return &Session{
		ID:         id,
		RemoteAddr: remoteAddr,
		push:       make(chan resp.Value, pushQueueSize),
	}
}

// Close asks the server to send the reply of the CURRENT command and then
// disconnect this client. The QUIT command uses it.
func (s *Session) Close() {
	s.closeAfterReply.Store(true)
}

// ---------- asynchronous delivery ----------

// Push queues a message to be sent to this client at some later time, from any
// goroutine. It NEVER blocks: PUBLISH calls it for every subscriber and must
// not be held up by one slow client.
//
// It returns false if the message was not queued:
//   - the session has no queue (a bare &Session{} in a test), or
//   - the queue is full. The client is too slow, so it is disconnected.
func (s *Session) Push(v resp.Value) bool {
	if s.push == nil {
		return false
	}
	select {
	case s.push <- v:
		return true
	default:
		// "select with a default" is Go's non-blocking send: if the channel
		// cannot take the value right now, run the default branch instead of
		// waiting.
		s.Close()
		if s.kill != nil {
			s.kill()
		}
		return false
	}
}

// Outbox is the receiving end of the push queue. The connection's writer
// goroutine reads it; tests can read it to see what a subscriber was sent.
func (s *Session) Outbox() <-chan resp.Value { return s.push }

// QueueReply adds an extra reply that the connection sends after the current
// command's own reply. A command that wants to send ONLY queued replies
// returns the zero resp.Value, which the connection loop treats as "nothing
// more to say" when replies were queued.
func (s *Session) QueueReply(v resp.Value) { s.replies = append(s.replies, v) }

// takeReplies returns and clears the queued replies. Used by handleConn.
func (s *Session) takeReplies() []resp.Value {
	r := s.replies
	s.replies = nil
	return r
}

// ---------- subscriptions ----------

// AddChannel records a channel subscription. It reports false if the client
// was already subscribed to it.
func (s *Session) AddChannel(name string) bool {
	if s.channels == nil {
		s.channels = make(map[string]struct{})
	}
	if _, ok := s.channels[name]; ok {
		return false
	}
	s.channels[name] = struct{}{}
	return true
}

// RemoveChannel forgets a channel subscription and reports whether it existed.
func (s *Session) RemoveChannel(name string) bool {
	_, ok := s.channels[name]
	delete(s.channels, name) // deleting from a nil map is allowed and does nothing
	return ok
}

// AddPattern records a pattern subscription (PSUBSCRIBE). It reports false if
// the client already had it.
func (s *Session) AddPattern(pattern string) bool {
	if s.patterns == nil {
		s.patterns = make(map[string]struct{})
	}
	if _, ok := s.patterns[pattern]; ok {
		return false
	}
	s.patterns[pattern] = struct{}{}
	return true
}

// RemovePattern forgets a pattern subscription and reports whether it existed.
func (s *Session) RemovePattern(pattern string) bool {
	_, ok := s.patterns[pattern]
	delete(s.patterns, pattern)
	return ok
}

// SubCount is the number of channels plus patterns this client is subscribed
// to. While it is above zero the client is in "subscribed mode" and may only
// run a handful of commands.
func (s *Session) SubCount() int { return len(s.channels) + len(s.patterns) }

// Channels returns the subscribed channel names, sorted.
func (s *Session) Channels() []string { return sortedKeys(s.channels) }

// Patterns returns the subscribed patterns, sorted.
func (s *Session) Patterns() []string { return sortedKeys(s.patterns) }

// sortedKeys lists the keys of a set in a stable order.
func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

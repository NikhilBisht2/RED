package command

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"red/internal/pubsub"
	"red/internal/resp"
	"red/internal/server"
	"red/internal/store"
)

// Flag describes a property of a command. Flags are bit values so they can be
// combined: FlagWrite | FlagReadOnly would be allowed, though no command needs both.
type Flag uint8

const (
	// FlagWrite marks commands that can change data. They run while holding
	// the registry's write lock, and after a successful one the Registry calls
	// its write hook (the append-only file uses it to log the command).
	FlagWrite Flag = 1 << iota
	// FlagReadOnly marks commands that never change data.
	FlagReadOnly
	// FlagExclusive marks commands that must run with NO write in flight but
	// are not themselves logged (BGREWRITEAOF). Like FlagWrite they hold the
	// write lock; unlike it they never reach the write hook.
	FlagExclusive
	// FlagTx marks the transaction commands (MULTI, EXEC, DISCARD). They are
	// never queued inside a transaction and they take the locks themselves.
	FlagTx
)

// Handler runs one command. args[0] is the command name as the client typed
// it, args[1:] are the arguments. It returns the reply to send.
type Handler func(c *Context, args [][]byte) resp.Value

// Command is the definition of one command.
type Command struct {
	// Name is the lower-case command name, e.g. "get".
	Name string

	// Arity is the allowed number of items in args, INCLUDING the command name
	// (this is the convention real Redis uses, so error messages match):
	//
	//	Arity > 0  exactly that many      GET key              -> 2
	//	Arity < 0  at least -Arity        SET key value [...]  -> -3
	Arity int

	Flags Flag
	Fn    Handler
}

// Context is what a handler needs to do its job. A fresh one is built for each
// command execution.
type Context struct {
	Store    store.Store
	Session  *server.Session // the client that sent the command (never nil on a real connection)
	Registry *Registry       // for the few commands that need the registry itself (pub/sub, EXEC)

	// now is the time this command started. It is read ONCE per command, so
	// the handler (which computes expiry times from it) and the write log (which
	// stores them as absolute times) agree to the millisecond.
	now time.Time
}

// Now returns the instant this command started executing. Handlers use it
// instead of time.Now() so that tests can drive time with a fake clock.
func (c *Context) Now() time.Time { return c.now }

// Registry maps command names to Commands and runs them. It implements
// server.Handler, so the server can use it directly.
//
// The command table is only modified while the registry is being set up, and
// afterwards every connection goroutine just reads it, so lookups need no lock.
//
// # The two locks
//
// Commands from different clients run concurrently, and the store protects
// itself, so most commands need no extra locking. Two guarantees need more:
//
//	writeMu  makes "run a write command AND log it" one indivisible step.
//	         Without it, two clients could execute SET x 1 and SET x 2 in one
//	         order but append them to the log in the other, and a restart
//	         would restore a different value than the one clients saw. The
//	         store already serialises writes with its own mutex, so this lock
//	         costs almost nothing.
//
//	execMu   makes a transaction atomic. Every ordinary command holds it for
//	         READING (so any number run together); EXEC takes it for WRITING,
//	         which waits for running commands to finish and keeps new ones out
//	         until the whole transaction is done. Nobody can observe the
//	         middle of a transaction.
//
// Lock order is always execMu, then writeMu, then the store's own mutex. As
// long as every code path follows it, deadlock is impossible.
type Registry struct {
	cmds     map[string]*Command
	store    store.Store
	now      func() time.Time
	onWrite  func(now time.Time, args [][]byte) error // the write hook (nil = no logging)
	health   func() error                             // nil while the log is healthy (nil func = no persistence)
	rewrite  func() error                             // compacts the AOF (nil = persistence off)
	settings map[string]string                        // runtime configuration reported by CONFIG GET
	broker   *pubsub.Broker

	writeMu sync.Mutex
	execMu  sync.RWMutex
}

// compile-time proof that *Registry can be plugged into server.New
var _ server.Handler = (*Registry)(nil)
var _ server.SessionCloser = (*Registry)(nil)

// Option customises a Registry in NewRegistry.
type Option func(*Registry)

// WithClock sets the clock used to compute expiry times. In tests, give the
// registry and the store the SAME fake clock: EXPIRE turns "10 seconds" into
// an absolute time with this clock and the store compares it using ITS clock.
func WithClock(now func() time.Time) Option {
	return func(r *Registry) { r.now = now }
}

// WithWriteHook sets a function that is called after every successful write
// command with the arguments to LOG and the instant the command ran. The
// append-only file uses this, so no command handler ever has to think about
// persistence.
//
// The hook returns an error when the command could not be logged. The client
// then gets an error reply instead of OK, because the write is applied in
// memory but would not survive a restart (see persistence.AOF.Append for the
// full failure contract).
//
// The arguments are not always what the client typed: relative expiry times
// are rewritten to absolute ones first (see loggableArgs). The hook is called
// while the registry's write lock is held, so calls arrive in exactly the order
// the commands ran, one at a time.
func WithWriteHook(fn func(now time.Time, args [][]byte) error) Option {
	return func(r *Registry) { r.onWrite = fn }
}

// WithPersistenceHealth sets a function that reports whether the log is
// healthy (nil) or broken (an error). While it reports an error every write
// command is refused up front with -MISCONF, before it touches the data, so
// the server stops accepting writes it cannot persist. BGREWRITEAOF is exempt:
// it is how the log is repaired. INFO also reports this status.
func WithPersistenceHealth(fn func() error) Option {
	return func(r *Registry) { r.health = fn }
}

// WithSettings provides the real runtime configuration that CONFIG GET
// reports (for example "appendonly" -> "yes"). Settings not given here keep
// their built-in defaults.
func WithSettings(settings map[string]string) Option {
	return func(r *Registry) {
		r.settings = make(map[string]string, len(settings))
		for k, v := range settings {
			r.settings[k] = v
		}
	}
}

// WithRewrite sets the function BGREWRITEAOF calls to compact the append-only
// file. It runs while the write lock is held, so no write can slip in between
// the snapshot and the swap. Without it, BGREWRITEAOF answers with an error.
func WithRewrite(fn func() error) Option {
	return func(r *Registry) { r.rewrite = fn }
}

// WithBroker makes the registry use an existing pub/sub broker instead of
// creating its own. Tests use it to look inside the broker.
func WithBroker(b *pubsub.Broker) Option {
	return func(r *Registry) { r.broker = b }
}

// NewRegistry creates a registry with every built-in command registered.
func NewRegistry(st store.Store, opts ...Option) *Registry {
	r := &Registry{
		cmds:  make(map[string]*Command),
		store: st,
		now:   time.Now,
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.broker == nil {
		r.broker = pubsub.NewBroker()
	}
	registerServerCommands(r)
	registerStringCommands(r)
	registerKeyCommands(r)
	registerListCommands(r)
	registerHashCommands(r)
	registerZSetCommands(r)
	registerPubSubCommands(r)
	registerTxCommands(r)
	registerPersistenceCommands(r)
	return r
}

// Register adds a command. It PANICS on an invalid or duplicate definition:
// those are programming mistakes that must be found at startup, not at the
// moment a client sends the command.
func (r *Registry) Register(c Command) {
	name := strings.ToLower(c.Name)
	switch {
	case name == "":
		panic("command: empty command name")
	case len(name) > maxNameLen:
		panic(fmt.Sprintf("command: name %q is longer than %d bytes", name, maxNameLen))
	case c.Fn == nil:
		panic(fmt.Sprintf("command: %q has no handler", name))
	case c.Arity == 0:
		panic(fmt.Sprintf("command: %q has arity 0 (it must be at least 1, since the name counts)", name))
	}
	if _, exists := r.cmds[name]; exists {
		panic(fmt.Sprintf("command: %q is registered twice", name))
	}
	c.Name = name
	r.cmds[name] = &c
}

// Names returns all registered command names, sorted.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.cmds))
	for name := range r.cmds {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// maxNameLen is the longest command name; it sizes the lookup buffer below.
const maxNameLen = 32

// lookup finds a command by name, ignoring case ("SET", "set" and "sEt" are
// the same command).
//
// It lower-cases into a stack buffer and looks up m[string(buf)]. The Go
// compiler recognises that exact form and does the map lookup WITHOUT
// allocating a string, so finding a command costs no heap memory. This runs
// once per command, so it matters.
func (r *Registry) lookup(name []byte) *Command {
	var buf [maxNameLen]byte
	if len(name) > len(buf) {
		return nil
	}
	for i, c := range name {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return r.cmds[string(buf[:len(name)])]
}

// arityOK checks the argument count against a Command.Arity.
func arityOK(arity, n int) bool {
	if arity > 0 {
		return n == arity
	}
	return n >= -arity
}

// replyQueued is the answer to a command accepted into a transaction.
var replyQueued = resp.SimpleString("QUEUED")

// allowedWhileSubscribed lists the only commands a client in "subscribed mode"
// may run (the RESP2 rule; real Redis also allows RESET, which we do not have).
var allowedWhileSubscribed = map[string]bool{
	"subscribe": true, "unsubscribe": true, "psubscribe": true, "punsubscribe": true,
	"ping": true, "quit": true,
}

// resolve finds the command for args and checks its argument count. On failure
// it returns a nil command and the error reply to send.
func (r *Registry) resolve(args [][]byte) (*Command, resp.Value) {
	if len(args) == 0 { // the server never sends this, but be safe
		return nil, unknownCommand(nil)
	}
	cmd := r.lookup(args[0])
	if cmd == nil {
		return nil, unknownCommand(args[0])
	}
	if !arityOK(cmd.Arity, len(args)) {
		return nil, wrongArgs(cmd.Name)
	}
	return cmd, resp.Value{}
}

// Execute runs one command and returns its reply. It is what the server calls.
//
// Steps:
//  1. find the command and check its argument count;
//  2. apply the session rules: a subscribed client may only run a few
//     commands, and a client inside MULTI has its commands queued;
//  3. take the read side of execMu (so a running EXEC cannot be interleaved);
//  4. run the command, under the write lock if it can change data, and log it.
func (r *Registry) Execute(args [][]byte, s *server.Session) resp.Value {
	cmd, bad := r.resolve(args)
	if cmd == nil {
		// Inside a transaction a bad command poisons it: EXEC will refuse.
		if s != nil && s.InMulti {
			s.TxAborted = true
		}
		return bad
	}

	if s != nil {
		if s.SubCount() > 0 && !allowedWhileSubscribed[cmd.Name] {
			return resp.Error("ERR Can't execute '" + cmd.Name +
				"': only (P)SUBSCRIBE / (P)UNSUBSCRIBE / PING / QUIT are allowed in this context")
		}
		if s.InMulti && cmd.Flags&FlagTx == 0 {
			s.TxQueue = append(s.TxQueue, args)
			return replyQueued
		}
	}

	// MULTI / EXEC / DISCARD manage the locks themselves (EXEC needs the
	// WRITE side of execMu, which cannot be taken while holding the read side).
	if cmd.Flags&FlagTx != 0 {
		ctx := Context{Store: r.store, Session: s, Registry: r, now: r.now()}
		return cmd.Fn(&ctx, args)
	}

	r.execMu.RLock()
	defer r.execMu.RUnlock()
	return r.run(cmd, args, s, r.now(), nil)
}

// run executes one already-validated command. The caller holds execMu (read
// side for a normal command, write side inside EXEC).
//
// For a write command it holds writeMu across the handler AND the log call.
//
// now is the instant the command starts. A normal command reads the clock once
// for itself; every command inside one EXEC shares the EXEC's instant, so the
// whole transaction happens "at the same time" (as in Redis).
//
// collect is nil for a normal command: the write hook is called right here.
// Inside EXEC it is non-nil: the log entries are appended to it instead, so
// EXEC can write the whole transaction to the log as one MULTI ... EXEC block.
func (r *Registry) run(cmd *Command, args [][]byte, s *server.Session, now time.Time, collect *[][][]byte) resp.Value {
	ctx := Context{Store: r.store, Session: s, Registry: r, now: now}

	if cmd.Flags&(FlagWrite|FlagExclusive) == 0 {
		return cmd.Fn(&ctx, args)
	}

	r.writeMu.Lock()
	defer r.writeMu.Unlock()

	// Refuse writes up front while the log is broken: better an honest error
	// than data that is acknowledged but would vanish on restart. (Exclusive
	// commands like BGREWRITEAOF still run: they are the way back to health.)
	if cmd.Flags&FlagWrite != 0 {
		if err := r.persistenceError(); err != nil {
			return writesDisabledReply(err)
		}
	}

	reply := cmd.Fn(&ctx, args)

	// Only log commands that succeeded. A command can also "succeed" without
	// changing anything (SET NX on an existing key); logging it is harmless
	// because replaying it makes the same no-op decision.
	if cmd.Flags&FlagWrite != 0 && r.onWrite != nil && reply.Typ != resp.TypeError {
		entry := loggableArgs(args, ctx.now)
		if collect != nil {
			*collect = append(*collect, entry)
		} else if err := r.onWrite(now, entry); err != nil {
			// The command already ran, so the change is in memory but not in
			// the log. Do not pretend otherwise.
			return persistFailedReply(err)
		}
	}
	return reply
}

// persistenceError returns the log's current failure, or nil if the log is
// healthy or persistence is off.
func (r *Registry) persistenceError() error {
	if r.health == nil {
		return nil
	}
	return r.health()
}

// oneLine makes an error message safe to put in a RESP error (no CR or LF).
func oneLine(err error) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(err.Error())
}

// writesDisabledReply answers a write that was refused because the log is broken.
func writesDisabledReply(err error) resp.Value {
	return resp.Error("MISCONF The append-only file cannot be written (" + oneLine(err) +
		"), so write commands are disabled. Fix the problem, then run BGREWRITEAOF to recover.")
}

// persistFailedReply answers a write that ran but could not be logged.
func persistFailedReply(err error) resp.Value {
	return resp.Error("MISCONF Could not write to the append-only file (" + oneLine(err) +
		"): this write was applied in memory but is NOT persisted, and further writes are disabled until BGREWRITEAOF succeeds.")
}

// SessionClosed implements server.SessionCloser. The server calls it once when
// a client's connection ends; we remove the client from every pub/sub channel
// so the broker does not keep (and keep pushing to) a dead session.
func (r *Registry) SessionClosed(s *server.Session) {
	for _, ch := range s.Channels() {
		r.broker.Unsubscribe(s, ch)
		s.RemoveChannel(ch)
	}
	for _, p := range s.Patterns() {
		r.broker.PUnsubscribe(s, p)
		s.RemovePattern(p)
	}
}

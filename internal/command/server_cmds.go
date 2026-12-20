package command

import (
	"sort"
	"strconv"
	"strings"

	"red/internal/resp"
	"red/internal/store"
)

// registerServerCommands registers the commands that are about the server and
// the connection rather than about keys, plus a few stubs that real clients
// send when they connect.
func registerServerCommands(r *Registry) {
	r.Register(Command{Name: "ping", Arity: -1, Flags: FlagReadOnly, Fn: cmdPing})
	r.Register(Command{Name: "echo", Arity: 2, Flags: FlagReadOnly, Fn: cmdEcho})
	r.Register(Command{Name: "quit", Arity: -1, Flags: FlagReadOnly, Fn: cmdQuit})
	r.Register(Command{Name: "dbsize", Arity: 1, Flags: FlagReadOnly, Fn: cmdDBSize})
	r.Register(Command{Name: "flushall", Arity: -1, Flags: FlagWrite, Fn: cmdFlushAll})
	r.Register(Command{Name: "flushdb", Arity: -1, Flags: FlagWrite, Fn: cmdFlushAll}) // only one database: same thing
	r.Register(Command{Name: "info", Arity: -1, Flags: FlagReadOnly, Fn: cmdInfo})

	// Compatibility stubs (see the comments on each handler).
	r.Register(Command{Name: "command", Arity: -1, Flags: FlagReadOnly, Fn: cmdCommand})
	r.Register(Command{Name: "config", Arity: -2, Flags: FlagReadOnly, Fn: cmdConfig})
	r.Register(Command{Name: "select", Arity: 2, Flags: FlagReadOnly, Fn: cmdSelect})
	r.Register(Command{Name: "client", Arity: -2, Flags: FlagReadOnly, Fn: cmdClient})
}

// PING          -> +PONG
// PING message  -> the message, as a bulk string
//
// While the client is subscribed (pub/sub), PING answers with the array
// ["pong", message] instead, so it cannot be confused with a pushed message.
func cmdPing(c *Context, args [][]byte) resp.Value {
	if len(args) <= 2 && c.Session != nil && c.Session.SubCount() > 0 {
		return pingSubscribed(args)
	}
	switch len(args) {
	case 1:
		return resp.SimpleString("PONG")
	case 2:
		return resp.Bulk(args[1])
	default:
		return wrongArgs("ping") // arity -1 allows any count, so we check the upper bound ourselves
	}
}

// ECHO message -> the message.
func cmdEcho(c *Context, args [][]byte) resp.Value {
	return resp.Bulk(args[1])
}

// QUIT -> +OK, then the server closes the connection. Session.Close only
// raises a flag; the connection loop sends this reply first and then hangs up.
func cmdQuit(c *Context, args [][]byte) resp.Value {
	if c.Session != nil {
		c.Session.Close()
	}
	return replyOK
}

// DBSIZE -> number of keys.
func cmdDBSize(c *Context, args [][]byte) resp.Value {
	return resp.Integer(int64(c.Store.Len()))
}

// FLUSHALL [ASYNC|SYNC] and FLUSHDB: delete everything. The modes make no
// difference here (we always delete synchronously) but clients may send them.
func cmdFlushAll(c *Context, args [][]byte) resp.Value {
	if len(args) > 2 {
		return errReply(errSyntax)
	}
	if len(args) == 2 && !equalFold(args[1], "async") && !equalFold(args[1], "sync") {
		return errReply(errSyntax)
	}
	c.Store.Clear()
	return replyOK
}

// INFO: a bulk string made of "# Section" headers and "name:value" lines
// separated by \r\n. Keep it small; add fields as the server grows.
func cmdInfo(c *Context, args [][]byte) resp.Value {
	var b strings.Builder
	b.WriteString("# Server\r\n")
	b.WriteString("redisgo_version:0.1.0\r\n")
	b.WriteString("\r\n# Persistence\r\n")
	if c.Registry.health == nil {
		b.WriteString("aof_enabled:0\r\n")
	} else {
		b.WriteString("aof_enabled:1\r\n")
		if err := c.Registry.health(); err != nil {
			b.WriteString("aof_last_write_status:err\r\n")
			b.WriteString("aof_last_error:" + oneLine(err) + "\r\n")
		} else {
			b.WriteString("aof_last_write_status:ok\r\n")
		}
	}
	b.WriteString("\r\n# Keyspace\r\n")
	if n := c.Store.Len(); n > 0 {
		b.WriteString("db0:keys=" + strconv.Itoa(n) + "\r\n")
	}
	return resp.Bulk([]byte(b.String()))
}

// ---------- compatibility stubs ----------
//
// Real clients send "probe" commands right after connecting. Answering them
// with an empty array or OK is enough to keep them quiet:
//
//	redis-cli        COMMAND DOCS
//	redis-benchmark  CONFIG GET save, CONFIG GET appendonly
//	client libraries CLIENT SETINFO, CLIENT SETNAME, SELECT 0

// COMMAND [anything]: Redis returns a description of every command. We return
// an empty list, which clients accept.
func cmdCommand(c *Context, args [][]byte) resp.Value {
	return replyEmptyArray
}

// defaultSettings are what CONFIG GET reports when the engine did not say
// otherwise (WithSettings). redis-benchmark asks for "save" and "appendonly" at
// startup and prints a warning if it gets no answer. engine.Open overrides
// "appendonly" and "appendfsync" with the real runtime values.
var defaultSettings = map[string]string{
	"appendonly": "no",
	"save":       "",
}

// configEntries returns the settings CONFIG GET can report, sorted by name:
// the defaults overlaid with the runtime configuration.
func (r *Registry) configEntries() []struct{ name, value string } {
	merged := make(map[string]string, len(defaultSettings)+len(r.settings))
	for k, v := range defaultSettings {
		merged[k] = v
	}
	for k, v := range r.settings {
		merged[k] = v
	}
	names := make([]string, 0, len(merged))
	for k := range merged {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]struct{ name, value string }, len(names))
	for i, k := range names {
		out[i].name, out[i].value = k, merged[k]
	}
	return out
}

// CONFIG GET pattern [pattern ...] -> a flat array: name, value, name, value ...
// for every setting whose name matches a pattern (the same glob syntax as KEYS).
// Other CONFIG subcommands are refused instead of pretending to work.
func cmdConfig(c *Context, args [][]byte) resp.Value {
	if !equalFold(args[1], "get") {
		return resp.Error("ERR CONFIG " + strings.ToUpper(string(args[1])) + " is not supported")
	}
	if len(args) < 3 {
		return wrongArgs("config|get")
	}
	items := []resp.Value{}
	for _, cv := range c.Registry.configEntries() {
		for _, pattern := range args[2:] {
			if store.Match(string(pattern), cv.name) {
				items = append(items, resp.Bulk([]byte(cv.name)), resp.Bulk([]byte(cv.value)))
				break // a setting is listed once, even if two patterns match it
			}
		}
	}
	return resp.Array(items...)
}

// SELECT index: we have exactly one database, number 0.
func cmdSelect(c *Context, args [][]byte) resp.Value {
	n, ok := parseInt(args[1])
	if !ok {
		return errReply(errNotInteger)
	}
	if n != 0 {
		return errReply(errDBIndex)
	}
	return replyOK
}

// CLIENT SETNAME / SETINFO -> OK (accepted and ignored)
// CLIENT ID                -> this connection's id
// CLIENT GETNAME           -> null (names are not stored)
func cmdClient(c *Context, args [][]byte) resp.Value {
	switch {
	case equalFold(args[1], "setname"), equalFold(args[1], "setinfo"):
		return replyOK
	case equalFold(args[1], "id"):
		if c.Session == nil {
			return resp.Integer(0)
		}
		return resp.Integer(int64(c.Session.ID))
	case equalFold(args[1], "getname"):
		return replyNull
	default:
		return resp.Error("ERR unknown subcommand '" + string(args[1]) + "' for 'client'")
	}
}

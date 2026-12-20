package command

import (
	"red/internal/resp"
	"red/internal/server"
)

// Publish/subscribe commands. The broker (package pubsub) does the real work;
// this file translates the protocol.
//
// A client that has subscribed enters SUBSCRIBED MODE: until it unsubscribes
// from everything, the registry only lets it run (P)SUBSCRIBE, (P)UNSUBSCRIBE,
// PING and QUIT (see Registry.Execute), because in RESP2 the connection is now
// busy receiving pushed messages and replies could not be told apart from them.
//
// Not implemented: sharded pub/sub (SSUBSCRIBE, SPUBLISH), RESP3 push types and
// keyspace notifications.

func registerPubSubCommands(r *Registry) {
	r.Register(Command{Name: "subscribe", Arity: -2, Flags: FlagReadOnly, Fn: cmdSubscribe})
	r.Register(Command{Name: "unsubscribe", Arity: -1, Flags: FlagReadOnly, Fn: cmdUnsubscribe})
	r.Register(Command{Name: "psubscribe", Arity: -2, Flags: FlagReadOnly, Fn: cmdPSubscribe})
	r.Register(Command{Name: "punsubscribe", Arity: -1, Flags: FlagReadOnly, Fn: cmdPUnsubscribe})
	r.Register(Command{Name: "publish", Arity: 3, Flags: FlagReadOnly, Fn: cmdPublish})
	r.Register(Command{Name: "pubsub", Arity: -2, Flags: FlagReadOnly, Fn: cmdPubSub})
}

// confirmation builds the three item array a subscription command answers with:
//
//	["subscribe", <channel>, <how many subscriptions the client has now>]
//
// kind is "subscribe", "unsubscribe", "psubscribe" or "punsubscribe". A nil
// name becomes a null (UNSUBSCRIBE with nothing to unsubscribe from).
func confirmation(kind string, name []byte, count int) resp.Value {
	n := resp.NullBulk()
	if name != nil {
		n = resp.Bulk(name)
	}
	return resp.Array(resp.Bulk([]byte(kind)), n, resp.Integer(int64(count)))
}

// needSession is the error for pub/sub commands run without a connection.
var needSession = resp.Error("ERR this command needs a client connection")

// subscribeLike implements SUBSCRIBE and PSUBSCRIBE. Each name gets its OWN
// confirmation, so one command produces several replies. They are queued on
// the session; returning the zero Value tells the connection loop that the
// queued replies are the whole answer.
func subscribeLike(c *Context, args [][]byte, pattern bool) resp.Value {
	s := c.Session
	if s == nil {
		return needSession
	}
	kind := "subscribe"
	if pattern {
		kind = "psubscribe"
	}
	for _, raw := range args[1:] {
		name := string(raw)
		if pattern {
			if s.AddPattern(name) {
				c.Registry.broker.PSubscribe(s, name)
			}
		} else if s.AddChannel(name) {
			c.Registry.broker.Subscribe(s, name)
		}
		s.QueueReply(confirmation(kind, raw, s.SubCount()))
	}
	return resp.Value{}
}

// unsubscribeLike implements UNSUBSCRIBE and PUNSUBSCRIBE. With no names it
// leaves everything of its kind.
func unsubscribeLike(c *Context, args [][]byte, pattern bool) resp.Value {
	s := c.Session
	if s == nil {
		return needSession
	}
	kind := "unsubscribe"
	current := s.Channels
	if pattern {
		kind, current = "punsubscribe", s.Patterns
	}

	var names []string
	if len(args) > 1 {
		for _, a := range args[1:] {
			names = append(names, string(a))
		}
	} else {
		names = current()
	}

	if len(names) == 0 { // nothing to leave: Redis still answers once
		s.QueueReply(confirmation(kind, nil, s.SubCount()))
		return resp.Value{}
	}
	for _, name := range names {
		if pattern {
			if s.RemovePattern(name) {
				c.Registry.broker.PUnsubscribe(s, name)
			}
		} else if s.RemoveChannel(name) {
			c.Registry.broker.Unsubscribe(s, name)
		}
		s.QueueReply(confirmation(kind, []byte(name), s.SubCount()))
	}
	return resp.Value{}
}

func cmdSubscribe(c *Context, args [][]byte) resp.Value    { return subscribeLike(c, args, false) }
func cmdPSubscribe(c *Context, args [][]byte) resp.Value   { return subscribeLike(c, args, true) }
func cmdUnsubscribe(c *Context, args [][]byte) resp.Value  { return unsubscribeLike(c, args, false) }
func cmdPUnsubscribe(c *Context, args [][]byte) resp.Value { return unsubscribeLike(c, args, true) }

// PUBLISH channel message -> how many clients received it.
func cmdPublish(c *Context, args [][]byte) resp.Value {
	return resp.Integer(int64(c.Registry.broker.Publish(string(args[1]), args[2])))
}

// PUBSUB CHANNELS [pattern] | NUMSUB [channel ...] | NUMPAT: introspection.
func cmdPubSub(c *Context, args [][]byte) resp.Value {
	b := c.Registry.broker
	switch {
	case equalFold(args[1], "channels") && len(args) <= 3:
		pattern := ""
		if len(args) == 3 {
			pattern = string(args[2])
		}
		names := b.Channels(pattern)
		items := make([]resp.Value, len(names))
		for i, n := range names {
			items[i] = resp.Bulk([]byte(n))
		}
		return resp.Array(items...)

	case equalFold(args[1], "numsub"):
		items := make([]resp.Value, 0, 2*(len(args)-2))
		for _, ch := range args[2:] {
			items = append(items, resp.Bulk(ch), resp.Integer(int64(b.NumSub(string(ch)))))
		}
		return resp.Array(items...)

	case equalFold(args[1], "numpat") && len(args) == 2:
		return resp.Integer(int64(b.NumPat()))
	}
	return resp.Error("ERR unknown subcommand or wrong number of arguments for 'pubsub " + string(args[1]) + "'")
}

// pingSubscribed is PING's answer while subscribed. A plain +PONG would be
// indistinguishable from a message, so RESP2 uses an array: ["pong", <message>].
func pingSubscribed(args [][]byte) resp.Value {
	msg := []byte{}
	if len(args) == 2 {
		msg = args[1]
	}
	return resp.Array(resp.Bulk([]byte("pong")), resp.Bulk(msg))
}

// compile-time check that sessions can be subscribers of the broker.
var _ interface{ Push(resp.Value) bool } = (*server.Session)(nil)

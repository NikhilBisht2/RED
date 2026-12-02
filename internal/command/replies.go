// Package command implements the Redis commands: it receives the parsed
// arguments of one command, validates them, calls the store, and returns the
// reply as a resp.Value.
//
// It sits between the other packages:
//
//	server  --(args)-->  command.Registry  --(calls)-->  store
//	        <--(reply)--                   <--(data)----
//
// File layout:
//
//	replies.go      shared error values and ready-made replies    (this file)
//	args.go         argument parsing and time helpers
//	registry.go     Command, Registry: lookup, arity check, locks, dispatch, write hook
//	typed.go        updateTyped: the generic helper behind list/hash/zset commands
//	server_cmds.go  PING ECHO QUIT DBSIZE FLUSHALL INFO + client compatibility stubs
//	strings.go      SET GET SETNX SETEX PSETEX MGET MSET APPEND STRLEN INCR DECR INCRBY DECRBY
//	keys.go         DEL EXISTS TYPE KEYS EXPIRE PEXPIRE EXPIREAT PEXPIREAT TTL PTTL PERSIST
//	lists.go        LPUSH RPUSH LPOP RPOP LLEN LRANGE LINDEX LSET LTRIM LREM
//	hashes.go       HSET HMSET HSETNX HGET HMGET HDEL HEXISTS HLEN HGETALL HKEYS HVALS HINCRBY
//	zsets.go        ZADD ZREM ZINCRBY ZSCORE ZCARD ZRANK ZRANGE ZREVRANGE ZRANGEBYSCORE
//	pubsub.go       SUBSCRIBE UNSUBSCRIBE PSUBSCRIBE PUNSUBSCRIBE PUBLISH PUBSUB
//	tx.go           MULTI EXEC DISCARD
//	persist_cmds.go BGREWRITEAOF
//	logargs.go      loggableArgs: what gets written to the append-only file
package command

import (
	"errors"
	"fmt"

	"red/internal/resp"
)

// Error values.
//
// Why Go errors and not resp.Value? Most commands do their work inside a
// store.Update closure, and a closure can only report a failure by returning a
// Go error. The TEXT of each error is exactly the reply sent to the client,
// and errReply converts it at the end.
//
// By Redis convention an error message starts with an uppercase code
// ("ERR", "WRONGTYPE"). Client libraries read that first word to decide what
// kind of error happened.
var (
	errSyntax     = errors.New("ERR syntax error")
	errNotInteger = errors.New("ERR value is not an integer or out of range")
	errOverflow   = errors.New("ERR increment or decrement would overflow")
	errDBIndex    = errors.New("ERR DB index is out of range")
	errTooBig     = errors.New("ERR string exceeds maximum allowed size (512MB)")

	// Errors of the list, hash and sorted set commands.
	errNoSuchKey   = errors.New("ERR no such key")
	errIndexRange  = errors.New("ERR index out of range")
	errPositive    = errors.New("ERR value is out of range, must be positive")
	errHashNotInt  = errors.New("ERR hash value is not an integer")
	errNotFloat    = errors.New("ERR value is not a valid float")
	errNaN         = errors.New("ERR resulting score is not a number (NaN)")
	errMinMaxFloat = errors.New("ERR min or max is not a float")
	// the wrong-type error lives in the store package: store.ErrWrongType
)

// Ready-made replies. A resp.Value is never modified after it is built, so a
// single shared copy can be sent to any number of clients at the same time.
var (
	replyOK         = resp.SimpleString("OK")
	replyNull       = resp.NullBulk()
	replyZero       = resp.Integer(0)
	replyOne        = resp.Integer(1)
	replyEmptyArray = resp.Array()
)

// errReply turns a Go error into an error reply. If the message does not start
// with an uppercase error code, "ERR " is added so every reply is well formed.
func errReply(err error) resp.Value {
	msg := err.Error()
	if len(msg) == 0 || msg[0] < 'A' || msg[0] > 'Z' {
		msg = "ERR " + msg
	}
	return resp.Error(msg)
}

// wrongArgs is the reply for a wrong number of arguments. name is the
// lower-case command name, like Redis prints it.
func wrongArgs(name string) resp.Value {
	return resp.Error(fmt.Sprintf("ERR wrong number of arguments for '%s' command", name))
}

// maxEchoedName limits how much of a client-supplied command name we repeat in
// an error message, so a client cannot make us build huge replies.
const maxEchoedName = 128

// unknownCommand is the reply for a command that is not registered.
func unknownCommand(name []byte) resp.Value {
	if len(name) > maxEchoedName {
		name = name[:maxEchoedName]
	}
	// %q would add quotes and escapes; Redis prints the name inside single quotes.
	// (The writer also replaces any CR/LF in the text, so this cannot break the protocol.)
	return resp.Error(fmt.Sprintf("ERR unknown command '%s'", name))
}

// invalidExpire is the error for an expiry time that is zero, negative where
// that is not allowed, or too large to represent.
func invalidExpire(cmd string) error {
	return fmt.Errorf("ERR invalid expire time in '%s' command", cmd)
}

package command

import (
	"strings"
	"testing"

	"red/internal/resp"
	"red/internal/server"
)

func TestPing(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantReply(t, run(t, r, "PING"), resp.SimpleString("PONG"))
	wantBulk(t, run(t, r, "PING", "hello"), "hello")
	wantErr(t, run(t, r, "PING", "a", "b"), "ERR wrong number of arguments for 'ping'")
}

func TestEcho(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantBulk(t, run(t, r, "ECHO", "hi there"), "hi there")
	wantBulk(t, run(t, r, "ECHO", ""), "")
}

func TestDBSizeAndFlush(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	wantInt(t, run(t, r, "DBSIZE"), 0)
	run(t, r, "SET", "a", "1")
	run(t, r, "SET", "b", "2")
	wantInt(t, run(t, r, "DBSIZE"), 2)

	wantErr(t, run(t, r, "FLUSHALL", "BOGUS"), "ERR syntax error")
	wantErr(t, run(t, r, "FLUSHALL", "ASYNC", "x"), "ERR syntax error")
	wantInt(t, run(t, r, "DBSIZE"), 2) // a rejected FLUSHALL deletes nothing
	wantOK(t, run(t, r, "FLUSHALL"))
	wantInt(t, run(t, r, "DBSIZE"), 0)

	run(t, r, "SET", "c", "3")
	wantOK(t, run(t, r, "FLUSHDB", "async"))
	wantInt(t, run(t, r, "DBSIZE"), 0)
}

func TestInfo(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	run(t, r, "SET", "a", "1")
	got := run(t, r, "INFO")
	if got.Typ != resp.TypeBulkString {
		t.Fatalf("INFO must be a bulk string, got %s", show(got))
	}
	for _, want := range []string{"# Server", "# Keyspace", "db0:keys=1"} {
		if !strings.Contains(string(got.Bytes), want) {
			t.Errorf("INFO is missing %q:\n%s", want, got.Bytes)
		}
	}
}

func TestCompatibilityStubs(t *testing.T) {
	r, _, _ := newTestRegistry(t)

	wantReply(t, run(t, r, "COMMAND"), resp.Array())
	wantReply(t, run(t, r, "COMMAND", "DOCS"), resp.Array())
	wantReply(t, run(t, r, "CONFIG", "GET", "save"), resp.Array(bulk("save"), bulk("")))
	wantReply(t, run(t, r, "config", "get", "appendonly"), resp.Array(bulk("appendonly"), bulk("no")))
	wantReply(t, run(t, r, "CONFIG", "GET", "*"),
		resp.Array(bulk("appendonly"), bulk("no"), bulk("save"), bulk(""))) // every setting, listed once
	wantReply(t, run(t, r, "CONFIG", "GET", "save", "s*"), resp.Array(bulk("save"), bulk("")))
	wantReply(t, run(t, r, "CONFIG", "GET", "unknown-setting"), resp.Array())
	wantErr(t, run(t, r, "CONFIG", "GET"), "ERR wrong number of arguments")
	wantErr(t, run(t, r, "CONFIG", "SET", "save", ""), "ERR CONFIG SET is not supported")

	wantOK(t, run(t, r, "SELECT", "0"))
	wantErr(t, run(t, r, "SELECT", "1"), "ERR DB index is out of range")
	wantErr(t, run(t, r, "SELECT", "x"), "ERR value is not an integer")

	wantOK(t, run(t, r, "CLIENT", "SETNAME", "me"))
	wantOK(t, run(t, r, "CLIENT", "SETINFO", "LIB-NAME", "x"))
	wantNull(t, run(t, r, "CLIENT", "GETNAME"))
	wantInt(t, runAs(r, &server.Session{ID: 7}, "CLIENT", "ID"), 7)
	wantErr(t, run(t, r, "CLIENT", "KILL"), "ERR unknown subcommand")
}

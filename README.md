# RED: a Redis-compatible database in Go

<<<<<<< HEAD
![test](https://github.com/YOUR-USERNAME/RED/actions/workflows/test.yml/badge.svg)
=======
![ci](https://github.com/YOUR-USERNAME/RED/actions/workflows/test.yml/badge.svg)
>>>>>>> 7a20e8feee3a05b94fd385433a80aa4f8618ba9f

An in-memory database that speaks the Redis protocol (RESP2) over TCP. Standard
library only. Works with `redis-cli`, `redis-benchmark` and client libraries.

```
go run . -addr :6379 -aof appendonly.aof        # persistent
go run .                                        # memory only
redis-cli -p 6379 ping
```

Flags: `-addr`, `-aof <file>` (empty = no persistence), `-appendfsync always|everysec|no`,
`-idle-timeout`, `-max-clients`.

## Layout

| Package | Job |
|---|---|
| `internal/resp` | RESP parser and writer |
| `internal/store` | key space, TTLs, lazy + active expiry, atomic `Update` |
| `internal/ds` | `List` (linked list), `Hash`, `ZSet` (map + skip list with rank spans) |
| `internal/command` | every command, locking, the write hook, MULTI/EXEC |
| `internal/pubsub` | channel and pattern broker |
| `internal/persistence` | append-only file: append, replay, torn-tail repair, rewrite |
| `internal/engine` | assembles it all in the right order (replay, then open the log) |
| `internal/server` | TCP server, sessions, graceful shutdown |

## Commands

Strings, keys/expiry, lists, hashes, sorted sets (`ZADD ZREM ZINCRBY ZSCORE ZCARD
ZRANK ZRANGE ZREVRANGE ZRANGEBYSCORE`), pub/sub, transactions (`MULTI EXEC DISCARD`),
`BGREWRITEAOF`. Not implemented: blocking list pops, `WATCH`, ZADD options, streams,
sets, RESP3, replication.

## Persistence in one paragraph

Every successful write is appended to the AOF as a RESP command. Relative expiry
options are rewritten to absolute times, and a small `AOFTIME` marker records the
clock whenever it changes, so replay runs on the original timeline. Transactions
are logged as one `MULTI ... EXEC` block, so they apply entirely or not at all,
even across a crash. A half-written tail is cut off at startup.

## Tests and benchmarks

```
make race     # tests with the race detector
make cover    # coverage report
make bench    # micro-benchmarks
make fuzz     # fuzz the parsers
```

Results and methodology: see [BENCHMARKS.md](BENCHMARKS.md).

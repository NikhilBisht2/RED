# RED: a Redis-compatible database in Go

[![Tests](https://github.com/NikhilBisht2/RED/actions/workflows/test.yml/badge.svg)](https://github.com/NikhilBisht2/RED/actions/workflows/test.yml)

An in-memory database that speaks the Redis protocol (RESP2) over TCP. Standard
library only. Works with `redis-cli`, `redis-benchmark` and client libraries.

```
go run . -aof appendonly.aof        # persistent, listens on 127.0.0.1:6379
go run .                            # memory only
redis-cli -p 6379 ping
```

Flags: `-addr` (default `127.0.0.1:6379`), `-aof <file>` (empty = no persistence),
`-appendfsync always|everysec|no`, `-idle-timeout`, `-max-clients` (default 10000).

There is no authentication or TLS, so the server listens on loopback only by default.
Use `-addr :6379` only on a network you trust.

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

### When the log cannot be written

If an append fails (disk full, I/O error, failed `fsync` under `always`), the client is
**not** told `OK`:

- The write that hit the failure was already applied in memory, so it answers
  `-MISCONF ... applied in memory but is NOT persisted`. There is no rollback.
- The failure is sticky. From then on every write (and `EXEC` with writes) is refused
  up front with `-MISCONF`; reads, `PING`, `INFO` keep working.
- `INFO` shows `aof_last_write_status:err` and `aof_last_error`.
- `BGREWRITEAOF` is the way back: it rebuilds the log from memory, and on success
  writes resume. A restart before that restores exactly the writes that were logged.

## Known differences from Redis

- `BGREWRITEAOF` runs synchronously (writes pause while it runs); its reply says so.
- `MSET`/`MGET` are atomic, and `EXPIRE`-family commands support `NX|XX|GT|LT`.
- `INFO` is minimal; `CONFIG GET` reports only `appendonly`, `appendfsync`,
  `appendfilename`, `save`.
- One global store lock; no sharding. Request size is limited per field, not in
  aggregate, and there is no auth, ACL or TLS.

## Tests and benchmarks

```
make race     # tests with the race detector
make cover    # coverage report
make bench    # micro-benchmarks
make fuzz     # fuzz the parsers
```

Results and methodology: see [BENCHMARKS.md](BENCHMARKS.md).

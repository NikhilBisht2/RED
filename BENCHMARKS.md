# Benchmarks and testing

> Fill the tables below with numbers from YOUR machine and say what that machine
> is. Numbers without a machine description cannot be compared or trusted.

**Machine:** _CPU model, cores, RAM, OS, Go version (`go version`), disk type_

## Tests

```
go test -race ./...
```

| Package | What is tested | Coverage |
|---|---|---|
| `resp` | parser and writer, fuzzed | _run `make cover`_ |
| `store` | TTL expiry, atomic updates, glob matching (fuzzed) | |
| `ds` | list, hash, skip list checked against a simple model with random operations | |
| `command` | every command, transactions, pub/sub, write-ahead ordering, TCP end to end | |
| `persistence` | torn-tail recovery at every byte offset, rewrite, timestamps | |
| `engine` | restart scenarios: TTLs, transactions, crash mid-transaction, rewrite racing writers | |

Highlights worth mentioning:
- randomized model tests for the skip list (compares against a sorted slice, checks every internal invariant after every operation);
- a crash test that cuts the log at every possible byte of the last command;
- the log-ordering test, which was checked by deleting the lock and watching it fail.

## Micro-benchmarks (engine only, no network)

```
make bench
```

| Benchmark | ns/op | allocs/op |
|---|---|---|
| ExecuteSet | | |
| ExecuteGet | | |
| ExecuteIncr | | |
| ExecuteRPush | | |
| ExecuteZAdd | | |
| ExecuteZRank (50k members) | | |
| Append, fsync=no / everysec / always | | |
| Replay (100k commands) | | |

These call the registry directly, so they exclude TCP and parsing.

## Whole-server benchmark (over TCP)

Start the server, then in another terminal (needs `redis-benchmark`, which ships
with Redis; on Windows use WSL):

```
go run . -addr :6379
redis-benchmark -p 6379 -c 50 -n 200000 -t set,get,incr,lpush,zadd -q
redis-benchmark -p 6379 -c 50 -n 200000 -P 16 -t set,get -q      # pipelined
```

| Command | RED (req/s) | Real Redis, same machine (req/s) |
|---|---|---|
| SET | | |
| GET | | |
| INCR | | |
| LPUSH | | |
| ZADD | | |

Run real Redis on the same machine with the same flags so the comparison is fair,
and state clearly that RED has far fewer features. With persistence on, also record
`-appendfsync everysec` versus `always`.

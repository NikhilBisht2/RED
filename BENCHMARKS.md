# Benchmarks and testing

**Machine:** AMD Ryzen 7 6800HS (8 cores / 16 threads, `GOMAXPROCS=16`), Windows, amd64.
Go version: _run `go version` and paste it here_. RAM, disk type and power plan: _add_
(laptop results move with the power plan and thermals, so say which one was used).

All numbers below are from a single run of `make bench`. Treat differences of a few
percent as noise; re-run a few times (`-count=5`) before quoting small differences.

## Tests

```
go test -race ./...
```

All packages pass with the race detector.

| Package | What is tested | Coverage |
|---|---|---|
| `resp` | parser and writer, fuzzed | 91.3% |
| `store` | TTL expiry, atomic updates and multi-key `MSet`/`MGet`, conditional expiry, glob matching (fuzzed) | 98.4% |
| `ds` | list, hash, skip list checked against a simple model with random operations | 98.4% |
| `command` | every command, transactions, pub/sub, write-ahead ordering, `MSET`/`MGET` atomicity under concurrency, persistence-failure behaviour | 98.5% |
| `persistence` | torn-tail recovery at every byte offset, rewrite, timestamps, injected write failures and recovery | 88.8% |
| `engine` | restart scenarios: TTLs, transactions, crash mid-transaction, rewrite racing writers, broken log | 92.9% |
| `pubsub` | broker | 100% |
| `server` | connections, shutdown, defaults | 88.6% |
| **Total** | | **93.9%** |

Coverage was measured with Go 1.22 on Linux; re-run `make cover` on your toolchain
and update this column if it differs.

Highlights worth mentioning:
- randomized model tests for the skip list (compares against a sorted slice, checks every internal invariant after every operation);
- a crash test that cuts the log at every possible byte of the last command;
- the log-ordering test, which was checked by deleting the lock and watching it fail;
- the `MSET`/`MGET` atomicity test, which was checked by reverting to the old per-key `MSET` and watching it report a torn read;
- a disk-full test against the real binary: the failing write gets `-MISCONF`, later writes are refused, and `BGREWRITEAOF` restores service with no acknowledged data lost.

## Micro-benchmarks (engine only, no network)

```
make bench
```

| Benchmark | ns/op | B/op | allocs/op |
|---|---|---|---|
| ExecuteSet | 688 | 329 | 10 |
| ExecuteGet | 385 | 152 | 6 |
| ExecuteIncr | 1,182 | 240 | 10 |
| ExecuteRPush | 1,319 | 424 | 11 |
| ExecuteHSet | 1,237 | 398 | 13 |
| ExecuteZAdd | 1,473 | 512 | 16 |
| ExecuteZRank (50k members) | 1,335 | 400 | 10 |
| ExecutePublishNoSubscribers | 149 | 168 | 5 |

| Benchmark | Result | allocs/op |
|---|---|---|
| Append, fsync=no | 3,202 ns/op | 1 |
| Append, fsync=everysec | 3,239 ns/op | 1 |
| Append, fsync=always | 351,200 ns/op (about 2,850 synced writes/s) | 1 |
| Replay (100k commands) | 69.4 ms (about 1.44M commands/s) | 500,034 |

| Benchmark | ns/op | allocs/op |
|---|---|---|
| resp: parse a SET command | 385 (96 MB/s) | 4 |
| resp: write a SET reply | 91 | 0 |
| store: glob `Match` | 82 | 0 |
| store: `Get`, parallel | 122 | 0 |
| store: `Set`, parallel | 213 | 0 |

How to read these:
- The `Execute*` benchmarks call the registry directly, so they exclude TCP and
  parsing. They use `b.RunParallel`, so each ns/op is wall-clock time per operation
  **across 16 goroutines**, not the latency of one command. They also build each
  command with `fmt.Sprintf` inside the timed loop, so part of the cost (and some
  allocations) is the benchmark itself.
- `Set` (688 ns) is slower than `Get` (385 ns) because writes are serialized by the
  registry's write lock and the store lock, while reads only share the store lock.
- `fsync=always` is about 100x slower than `no` and `everysec`: the cost is the disk
  flush on this machine, not RED's code. `everysec` costs about the same as `no`
  because the flush happens in the background.
- Replay allocates about 5 times per command; that is the obvious place to look if
  startup time matters.

## Whole-server benchmark (over TCP)

RED ran on Windows; `redis-benchmark` ran in WSL2 on the same laptop and connected
across the WSL virtual network (`-h 172.20.80.1`). That network hop adds latency to
every request, so these numbers are lower than a loopback run would give.
Persistence during this run: _state whether RED was started with `-aof`, and which
`-appendfsync`_. Server started with `-addr :6379` (the default is loopback only).

```
redis-benchmark -h 172.20.80.1 -p 6379 -c 50 -n 200000 -t set,get,incr,lpush,zadd -q
redis-benchmark -h 172.20.80.1 -p 6379 -c 50 -n 200000 -P 16 -t set,get -q      # pipelined
```

50 clients, one request in flight per client:

| Command | RED (req/s) | RED p50 (ms) |
|---|---|---|
| SET | 73,746 | 0.415 |
| GET | 76,746 | 0.399 |
| INCR | 75,245 | 0.407 |
| LPUSH | 74,655 | 0.415 |
| ZADD | 68,587 | 0.431 |

Pipelined, 16 requests per batch (`-P 16`):

| Command | RED (req/s) | RED p50 (ms) |
|---|---|---|
| SET | 404,040 | 0.959 |
| GET | 735,294 | 0.471 |

How to read these:
- Without pipelining every command is limited by the round trip, not by RED. All five
  commands land within about 10% of each other (about 0.4 ms p50) even though
  ZADD does far more work than GET, which shows the client and the WSL network hop
  set the pace. The micro-benchmarks put the engine itself at roughly 1 microsecond
  per command.
- With pipelining the network cost is shared across 16 commands and RED reaches
  400k to 735k requests/s. GET is almost twice as fast as SET, which matches the
  micro-benchmarks: reads share the store lock, writes are serialized.
- INCR, LPUSH and ZADD were not run pipelined.
- p50 is the median only. Add p95/p99 from `redis-benchmark` without `-q` if you want
  to quote tail latency.

### Still to do

With persistence on, also record `-appendfsync everysec` versus `always`, and run
INCR, LPUSH and ZADD pipelined.

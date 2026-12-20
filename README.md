# RED

**A Redis-compatible, in-memory database written from scratch in Go, with a crash-safe append-only log**

[![Tests](https://github.com/NikhilBisht2/RED/actions/workflows/test.yml/badge.svg)](https://github.com/NikhilBisht2/RED/actions/workflows/test.yml)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![Coverage](https://img.shields.io/badge/coverage-93.9%25-brightgreen)
![Race detector](https://img.shields.io/badge/race%20detector-clean-brightgreen)
![Dependencies](https://img.shields.io/badge/dependencies-stdlib%20only-success)
![Protocol](https://img.shields.io/badge/protocol-RESP2-red)

RESP2 over TCP · Strings · Lists · Hashes · Sorted Sets · Pub/Sub · Transactions · AOF Persistence · Crash Recovery

---

## Highlights

|                          |                                                                                                              |
| ------------------------ | ------------------------------------------------------------------------------------------------------------ |
| **Drop-in compatible**   | Speaks RESP2, so `redis-cli`, `redis-benchmark` and client libraries just work                               |
| **Zero dependencies**    | Go standard library only                                                                                     |
| **Durable**              | Every successful write is appended to an AOF; `always`, `everysec` and `no` fsync policies                   |
| **Crash-safe**           | Torn-tail repair at startup, tested by cutting the log at **every byte offset** of the last command          |
| **Atomic transactions**  | `MULTI ... EXEC` is logged as one block, so it applies entirely or not at all, even across a crash           |
| **Honest about failure** | A failed log write is never answered with `OK`: clients get `-MISCONF`, and `BGREWRITEAOF` restores service  |
| **Well tested**          | **93.9%** statement coverage, **365** passing tests and subtests, race detector clean, fuzzed parsers        |

---

## Quick Start

```bash
go run . -aof appendonly.aof        # persistent, listens on 127.0.0.1:6379
go run .                            # memory only
redis-cli -p 6379 ping
```

```text
127.0.0.1:6379> SET greeting "hello"
OK
127.0.0.1:6379> EXPIRE greeting 60
(integer) 1
127.0.0.1:6379> ZADD board 100 alice 250 bob
(integer) 2
127.0.0.1:6379> ZRANGE board 0 -1 WITHSCORES
```

### Flags

| Flag            | Default          | Meaning                                                      |
| --------------- | ---------------- | ------------------------------------------------------------ |
| `-addr`         | `127.0.0.1:6379` | Address to listen on                                         |
| `-aof`          | _(empty)_        | Append-only file. Empty means memory only                    |
| `-appendfsync`  | `everysec`       | `always` \| `everysec` \| `no`                               |
| `-idle-timeout` | `0` (never)      | Disconnect idle clients after this long                      |
| `-max-clients`  | `0` (unlimited)  | Maximum simultaneous clients                                 |

> There is no authentication or TLS, so the server listens on loopback only by default.
> Use `-addr :6379` only on a network you trust.

---

## Test & Benchmark Dashboard

Everything below was measured on this codebase. Full methodology and caveats are in [BENCHMARKS.md](BENCHMARKS.md).

### At a glance

| Metric                              | Result                                          |
| ----------------------------------- | ----------------------------------------------- |
| Statement coverage (total)          | **93.9%**                                       |
| Test functions                      | **301** (+ 2 fuzz targets, 15 benchmarks)       |
| Passing tests (incl. subtests)      | **365**, 0 failures, 0 skipped                  |
| Race detector (`go test -race`)     | **Clean** across all packages                   |
| Production code / test code         | ~7.0k lines / ~7.8k lines (more test than code) |
| Registered commands                 | 75+                                             |
| Fastest operation (engine)          | **149 ns** (`PUBLISH`, no subscribers)          |
| Plain `GET` (engine)                | **385 ns**                                      |
| Plain `SET` (engine)                | **688 ns**                                      |
| Log append (`everysec`)             | **3.2 µs**, 1 alloc                             |
| Startup replay                      | **1.44 M commands/s** (100k commands in 69 ms) |

### Coverage by package

```text
resp         ██████████████████░░  91.3%
store        ███████████████████▌  98.4%
ds           ███████████████████▌  98.4%
command      ███████████████████▌  98.5%
persistence  █████████████████▌░░  88.8%
engine       ██████████████████▌░  92.9%
pubsub       ████████████████████ 100.0%
server       █████████████████▌░░  88.6%
─────────────────────────────────────────
TOTAL                              93.9%
```

| Package       | Tests | Coverage  | What is tested                                                                                                          |
| ------------- | ----: | --------: | ----------------------------------------------------------------------------------------------------------------------- |
| `resp`        |    18 |     91.3% | Parser and writer, fuzzed (`FuzzReadValue`)                                                                             |
| `store`       |    34 |     98.4% | TTL expiry, atomic updates, multi-key `MSet`/`MGet`, conditional expiry, glob matching (fuzzed with `FuzzMatch`)        |
| `ds`          |    20 |     98.4% | List, hash and skip list checked against a simple model with random operations                                          |
| `command`     |   126 |     98.5% | Every command, transactions, pub/sub, write-ahead ordering, `MSET`/`MGET` atomicity under concurrency, failure handling |
| `persistence` |    43 |     88.8% | Torn-tail recovery at every byte offset, rewrite, timestamps, injected write failures and recovery                      |
| `engine`      |    19 |     92.9% | Restart scenarios: TTLs, transactions, crash mid-transaction, rewrite racing writers, broken log                        |
| `pubsub`      |     9 |      100% | Channel and pattern broker                                                                                              |
| `server`      |    32 |     88.6% | Connections, graceful shutdown, defaults                                                                                |
| **Total**     | **301** | **93.9%** |                                                                                                                         |

### How the tests prove things, not just exercise them

- **Model-based skip list tests.** Random operations are compared against a plain sorted slice, and every internal invariant is checked after every single operation.
- **Crash at every byte.** The log is cut at every possible byte of the last command, and recovery must always produce a valid state.
- **Mutation-checked ordering test.** The log-ordering test was verified by deleting the lock and watching it fail.
- **Mutation-checked atomicity test.** The `MSET`/`MGET` test was verified by reverting to per-key `MSET` and watching it report a torn read.
- **Disk-full against the real binary.** The failing write gets `-MISCONF`, later writes are refused, and `BGREWRITEAOF` restores service with no acknowledged data lost.

### Micro-benchmarks (engine only, no network)

**Machine:** AMD Ryzen 7 6800HS (8 cores / 16 threads, `GOMAXPROCS=16`), Windows, amd64. Single run of `make bench`.

#### Commands

| Benchmark                      | ns/op | B/op | allocs/op |
| ------------------------------ | ----: | ---: | --------: |
| `ExecutePublishNoSubscribers`  |   149 |  168 |         5 |
| `ExecuteGet`                   |   385 |  152 |         6 |
| `ExecuteSet`                   |   688 |  329 |        10 |
| `ExecuteIncr`                  | 1,182 |  240 |        10 |
| `ExecuteHSet`                  | 1,237 |  398 |        13 |
| `ExecuteRPush`                 | 1,319 |  424 |        11 |
| `ExecuteZRank` (50k members)   | 1,335 |  400 |        10 |
| `ExecuteZAdd`                  | 1,473 |  512 |        16 |

```text
PUBLISH   ██                          149 ns
GET       ██████                      385 ns
SET       ███████████                 688 ns
INCR      ███████████████████        1182 ns
HSET      ████████████████████       1237 ns
RPUSH     █████████████████████      1319 ns
ZRANK     █████████████████████      1335 ns
ZADD      ████████████████████████   1473 ns
```

#### Persistence (AOF)

| Benchmark                    | Result                                       | allocs/op |
| ---------------------------- | -------------------------------------------- | --------: |
| Append, `fsync=no`           | 3,202 ns/op                                  |         1 |
| Append, `fsync=everysec`     | 3,239 ns/op                                  |         1 |
| Append, `fsync=always`       | 351,200 ns/op (about 2,850 synced writes/s)  |         1 |
| Replay (100k commands)       | 69.4 ms (about 1.44 M commands/s)            |   500,034 |

#### Protocol and store

| Benchmark                    | ns/op | allocs/op |
| ---------------------------- | ----: | --------: |
| `resp`: parse a `SET` command | 385 (96 MB/s) |         4 |
| `resp`: write a `SET` reply  |    91 |         0 |
| `store`: glob `Match`        |    82 |         0 |
| `store`: `Get`, parallel     |   122 |         0 |
| `store`: `Set`, parallel     |   213 |         0 |

#### How to read these numbers

- The `Execute*` benchmarks call the command registry directly, so they exclude TCP and parsing. They use `b.RunParallel`, so each ns/op is wall-clock time per operation **across 16 goroutines**, not the latency of one command. They also build each command with `fmt.Sprintf` inside the timed loop, so part of the cost is the benchmark itself.
- `SET` (688 ns) is slower than `GET` (385 ns) because writes are serialized by the registry's write lock and the store lock, while reads only share the store lock.
- `fsync=always` is about **110x** slower than `no` and `everysec`. The cost is the disk flush on the test machine, not RED's code. `everysec` costs about the same as `no` because the flush happens in the background.
- Replay allocates about 5 times per command, which is the obvious place to look if startup time matters.
- Differences of a few percent are noise. Re-run with `-count=5` before quoting small differences.

### Reproducing the results

```bash
make race     # go test -race -count=1 ./...
make cover    # coverage report + coverage.html
make bench    # micro-benchmarks with -benchmem
make fuzz     # fuzz the RESP parser and glob matcher, 30s each
```

The coverage figures above were re-verified on Linux with Go 1.27.5 and matched to the decimal.

### Whole-server benchmark (over TCP)

Not measured yet. To produce it, you need `redis-benchmark` (ships with Redis; on Windows use WSL):

```bash
go run . -addr :6379
redis-benchmark -p 6379 -c 50 -n 200000 -t set,get,incr,lpush,zadd -q
redis-benchmark -p 6379 -c 50 -n 200000 -P 16 -t set,get -q      # pipelined
```

For a fair comparison, run real Redis on the same machine with the same flags, and note that RED has far fewer features.

---

## Architecture

```mermaid
flowchart TB
    Client(["redis-cli / client library"])

    subgraph Net["Network"]
        SRV["server<br/>TCP, sessions, graceful shutdown"]
        RESP["resp<br/>RESP2 parser + writer"]
    end

    subgraph Core["Core"]
        REG["command<br/>registry, locking, MULTI/EXEC"]
        STORE["store<br/>key space, TTLs, lazy + active expiry"]
        DS["ds<br/>List, Hash, ZSet (skip list)"]
        PS["pubsub<br/>channel + pattern broker"]
    end

    subgraph Disk["Durability"]
        AOF[("persistence<br/>append-only file")]
    end

    ENG["engine<br/>assembles everything, replay then open log"]

    Client <--> SRV
    SRV <--> RESP
    SRV -->|"parsed command"| REG
    REG --> STORE
    STORE --> DS
    REG --> PS
    REG -->|"write hook"| AOF
    ENG -.->|"startup: replay"| AOF
    ENG -.->|"wires"| REG
```

| Package                | Job                                                                         |
| ---------------------- | --------------------------------------------------------------------------- |
| `internal/resp`        | RESP parser and writer                                                      |
| `internal/store`       | Key space, TTLs, lazy + active expiry, atomic `Update`                      |
| `internal/ds`          | `List` (linked list), `Hash`, `ZSet` (map + skip list with rank spans)      |
| `internal/command`     | Every command, locking, the write hook, MULTI/EXEC                          |
| `internal/pubsub`      | Channel and pattern broker                                                  |
| `internal/persistence` | Append-only file: append, replay, torn-tail repair, rewrite                 |
| `internal/engine`      | Assembles it all in the right order (replay, then open the log)             |
| `internal/server`      | TCP server, sessions, graceful shutdown                                     |

---

## Commands

| Group          | Commands                                                                                  |
| -------------- | ----------------------------------------------------------------------------------------- |
| Strings        | `GET SET SETNX SETEX PSETEX MGET MSET APPEND STRLEN INCR INCRBY DECR DECRBY` and more     |
| Keys / expiry  | `DEL EXISTS KEYS TYPE TTL PTTL EXPIRE PEXPIRE EXPIREAT PEXPIREAT PERSIST` (with `NX\|XX\|GT\|LT`) |
| Lists          | `LPUSH RPUSH LPOP RPOP LLEN LRANGE LINDEX LSET LREM LTRIM`                                |
| Hashes         | `HSET HSETNX HGET HMGET HMSET HDEL HEXISTS HLEN HKEYS HVALS HGETALL HINCRBY`              |
| Sorted sets    | `ZADD ZREM ZINCRBY ZSCORE ZCARD ZRANK ZRANGE ZREVRANGE ZRANGEBYSCORE`                     |
| Pub/Sub        | `SUBSCRIBE UNSUBSCRIBE PSUBSCRIBE PUNSUBSCRIBE PUBLISH PUBSUB`                            |
| Transactions   | `MULTI EXEC DISCARD`                                                                      |
| Server         | `PING ECHO INFO CONFIG CLIENT COMMAND SELECT DBSIZE FLUSHDB FLUSHALL BGREWRITEAOF QUIT`   |

**Not implemented:** blocking list pops, `WATCH`, `ZADD` options, streams, sets, RESP3, replication.

---

## Workflows

### Write path

Writes are serialized, applied to the store, then logged before the client is answered.

```mermaid
sequenceDiagram
    participant C as Client
    participant R as Registry (write lock)
    participant S as Store
    participant A as AOF

    C->>R: SET key value EX 60
    R->>S: apply write
    R->>A: append RESP command (relative EX becomes absolute time)
    alt append ok
        R-->>C: OK
    else disk full / I/O error / fsync failed
        R-->>C: -MISCONF applied in memory but NOT persisted
        Note over R,A: failure is sticky, later writes are refused up front
    end
```

### Startup and crash recovery

```mermaid
flowchart TD
    S(["engine.Open"]) --> A["Open AOF"]
    A --> B["Replay commands on the original timeline<br/>(AOFTIME markers drive the replay clock)"]
    B --> C{"Torn or half-written<br/>tail?"}
    C -->|"yes"| D["Cut the tail off at the last complete command"]
    C -->|"no"| E["Log is clean"]
    D --> F["Open the log for appending"]
    E --> F
    F --> G(["Ready: clients may now connect"])
```

### Transactions

```mermaid
flowchart LR
    M["MULTI"] --> Q["Commands queued<br/>(+QUEUED)"]
    Q --> E["EXEC"]
    E --> L["Logged as ONE<br/>MULTI ... EXEC block"]
    L --> R["All-or-nothing replay<br/>even across a crash"]
    Q --> D["DISCARD"]
```

---

## Persistence in one paragraph

Every successful write is appended to the AOF as a RESP command. Relative expiry options are rewritten to absolute times, and a small `AOFTIME` marker records the clock whenever it changes, so replay runs on the original timeline. Transactions are logged as one `MULTI ... EXEC` block, so they apply entirely or not at all, even across a crash. A half-written tail is cut off at startup.

### When the log cannot be written

If an append fails (disk full, I/O error, failed `fsync` under `always`), the client is **not** told `OK`:

- The write that hit the failure was already applied in memory, so it answers `-MISCONF ... applied in memory but is NOT persisted`. There is no rollback.
- The failure is sticky. From then on every write (and `EXEC` with writes) is refused up front with `-MISCONF`. Reads, `PING` and `INFO` keep working.
- `INFO` shows `aof_last_write_status:err` and `aof_last_error`.
- `BGREWRITEAOF` is the way back: it rebuilds the log from memory, and on success writes resume. A restart before that restores exactly the writes that were logged.

### fsync policies

| Policy     | Durability                                   | Cost (from the benchmarks above) |
| ---------- | -------------------------------------------- | -------------------------------- |
| `always`   | Survives power loss for every acknowledged write | ~351 µs per write (~2,850/s on the test disk) |
| `everysec` | Loses at most about a second on power loss   | ~3.2 µs per write                |
| `no`       | OS decides when to flush                     | ~3.2 µs per write                |

All three survive a process crash (`kill -9`, panic), because the bytes reach the OS cache on every append.

---

## Known differences from Redis

- `BGREWRITEAOF` runs synchronously (writes pause while it runs), and its reply says so.
- `MSET`/`MGET` are atomic, and `EXPIRE`-family commands support `NX|XX|GT|LT`.
- `INFO` is minimal. `CONFIG GET` reports only `appendonly`, `appendfsync`, `appendfilename` and `save`.
- One global store lock, no sharding.
- Request size is limited per field, not in aggregate.
- No auth, ACL or TLS.

---

## Limitations (deliberate simplifications)

- Single global store lock, so writes are serialized
- Synchronous AOF rewrite
- No replication, streams, sets or RESP3
- No blocking list operations, no `WATCH`
- Whole-server throughput versus real Redis not yet measured

---

## Possible Next Steps

- Whole-server benchmark with `redis-benchmark`, compared against real Redis
- Background (non-blocking) AOF rewrite
- Sharded key space to reduce lock contention
- Reduce per-command allocations in replay
- Sets, `WATCH`, and blocking list pops

---

## Project layout

```text
RED/
├── main.go                  # wires the packages together
├── Makefile                 # test, race, cover, bench, fuzz, run
├── BENCHMARKS.md            # methodology and full results
└── internal/
    ├── resp/                # protocol
    ├── store/               # key space and expiry
    ├── ds/                  # list, hash, sorted set
    ├── command/             # command implementations
    ├── pubsub/              # broker
    ├── persistence/         # AOF
    ├── engine/              # startup assembly
    └── server/              # TCP server
```
package persistence

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"red/internal/resp"
)

// TimeMarker is the name of the log entry that records the time. It is not a
// command a client can run (the registry has no such command); only the log and
// Replay use it.
const TimeMarker = "AOFTIME"

// timeMarker builds the marker entry for the given unix millisecond.
func timeMarker(ms int64) resp.Value {
	return resp.Array(resp.Bulk([]byte(TimeMarker)), resp.Bulk(strconv.AppendInt(nil, ms, 10)))
}

// ParseTimeMarker reports whether args is a time marker and, if so, the time it
// carries.
func ParseTimeMarker(args [][]byte) (time.Time, bool) {
	if len(args) != 2 || !strings.EqualFold(string(args[0]), TimeMarker) {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(string(args[1]), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(ms), true
}

// errClosed is returned by operations on an AOF that was closed (or whose file
// could not be reopened after a rewrite).
var errClosed = errors.New("persistence: the append-only file is closed")

// defaultSyncInterval is how often FsyncEverySec flushes to disk.
const defaultSyncInterval = time.Second

// Options configures Open.
type Options struct {
	// Path is the log file. It is created if it does not exist; its directory
	// must already exist.
	Path string

	// Fsync chooses how often the file is forced to disk. Required.
	Fsync FsyncPolicy

	// SyncInterval overrides the one second period of FsyncEverySec. Only
	// tests need it.
	SyncInterval time.Duration

	// Logger receives write errors. nil means slog.Default().
	Logger *slog.Logger
}

// AOF is the writing side of persistence. It is safe for concurrent use.
//
// All fields below mu are protected by it. One mutex for everything is enough:
// every operation is short, and Append already arrives one call at a time
// (the registry calls the write hook under its write lock).
type AOF struct {
	opts Options
	log  *slog.Logger

	mu     sync.Mutex
	f      *os.File     // nil once closed
	w      *resp.Writer // buffered writer over f
	dirty  bool         // bytes were written since the last fsync
	lastTS int64        // millisecond of the last timestamp marker written (0 = none yet in this file)
	err    error        // the most recent write error, if any

	// The background syncer (only for FsyncEverySec).
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// Open opens (creating if needed) the log for appending and starts the
// background syncer when the policy needs one.
//
// Call Replay BEFORE Open: replay may have to truncate a damaged tail, and the
// file must not be open for writing while that happens (Windows refuses).
func Open(opts Options) (*AOF, error) {
	if opts.Path == "" {
		return nil, errors.New("persistence: Options.Path is required")
	}
	if opts.Fsync < FsyncEverySec || opts.Fsync > FsyncNo {
		return nil, fmt.Errorf("persistence: invalid fsync policy %v", opts.Fsync)
	}
	if opts.SyncInterval <= 0 {
		opts.SyncInterval = defaultSyncInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	f, err := openAppend(opts.Path)
	if err != nil {
		return nil, err
	}
	a := &AOF{
		opts: opts,
		log:  opts.Logger,
		f:    f,
		w:    resp.NewWriter(f),
		stop: make(chan struct{}),
	}
	if opts.Fsync == FsyncEverySec {
		a.wg.Add(1)
		go a.syncLoop()
	}
	return a, nil
}

// openAppend opens path for appending. O_APPEND makes the operating system
// place every write at the current end of the file.
func openAppend(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("persistence: open %s: %w", path, err)
	}
	return f, nil
}

// Path returns the log file's path.
func (a *AOF) Path() string { return a.opts.Path }

// Err returns the most recent write error, or nil. A non-nil value means the
// log may be missing commands (for example the disk is full) and the data is no
// longer fully protected.
func (a *AOF) Err() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err
}

// Append logs one command that ran at time now. Its signature matches
// command.WithWriteHook, so the server plugs it in as a method value:
//
//	command.WithWriteHook(aof.Append)
//
// # Timestamps
//
// The log must be replayable on the SAME TIMELINE the commands originally ran
// on, because what a command does can depend on whether a key had expired by
// then. Take  SET a v1 PX 100,  200 ms later  SET a v2 NX:  the NX succeeds
// only because a had expired. Replayed an hour later against a clock that
// already shows a as long expired nothing would be wrong; but replayed with a
// clock that has not reached the deadline, the NX would fail and the data
// would diverge. So whenever the millisecond changes, a marker entry
//
//	AOFTIME <unix milliseconds>
//
// is written before the command, and Replay moves a replay clock to that time
// before running what follows. A zero now writes no marker (tests use that).
//
// The hook cannot return an error (the command already ran and was answered),
// so failures are logged and remembered in Err() instead.
func (a *AOF) Append(now time.Time, args [][]byte) {
	items := make([]resp.Value, len(args))
	for i, arg := range args {
		items[i] = resp.Bulk(arg)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return
	}

	if !now.IsZero() {
		if ms := now.UnixMilli(); ms != a.lastTS {
			marker := timeMarker(ms)
			if err := a.w.WriteValue(marker); err != nil {
				a.fail(err)
				return
			}
			a.lastTS = ms
		}
	}
	if err := a.w.WriteValue(resp.Array(items...)); err != nil {
		a.fail(err)
		return
	}
	// Hand the bytes to the OS right away (survives a crash of this process).
	if err := a.w.Flush(); err != nil {
		a.fail(err)
		return
	}
	a.dirty = true

	if a.opts.Fsync == FsyncAlways {
		if err := a.syncLocked(); err != nil {
			a.fail(err)
		}
	}
}

// fail records and reports a write error. Caller holds a.mu.
func (a *AOF) fail(err error) {
	a.err = err
	a.log.Error("append-only file write failed", "path", a.opts.Path, "err", err)
}

// Sync flushes buffered data and forces the file to disk now.
func (a *AOF) Sync() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return errClosed
	}
	return a.syncLocked()
}

// syncLocked is Sync for a caller that already holds a.mu. It skips the
// expensive fsync when nothing was written since the last one.
func (a *AOF) syncLocked() error {
	if err := a.w.Flush(); err != nil {
		return err
	}
	if !a.dirty {
		return nil
	}
	if err := a.f.Sync(); err != nil {
		return err
	}
	a.dirty = false
	return nil
}

// syncLoop is the FsyncEverySec worker: wake up periodically and fsync if
// anything was written. It exits when Close closes a.stop.
func (a *AOF) syncLoop() {
	defer a.wg.Done()
	ticker := time.NewTicker(a.opts.SyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := a.Sync(); err != nil && !errors.Is(err, errClosed) {
				a.mu.Lock()
				a.fail(err)
				a.mu.Unlock()
			}
		case <-a.stop:
			return
		}
	}
}

// Close stops the syncer, does a final flush and fsync, and closes the file.
// Call it AFTER the server has stopped accepting commands, or the last few
// writes could be lost. It is safe to call more than once.
func (a *AOF) Close() error {
	// Stop the syncer first and WAIT for it. It takes a.mu, so we must not
	// hold a.mu while waiting or the two would deadlock.
	a.stopOnce.Do(func() { close(a.stop) })
	a.wg.Wait()

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return nil
	}
	err := a.syncLocked()
	if cerr := a.f.Close(); err == nil {
		err = cerr
	}
	a.f = nil
	return err
}

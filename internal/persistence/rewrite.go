package persistence

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"red/internal/resp"
	"red/internal/store"
)

// A log that only grows is a problem: a million INCRs of one counter leave a
// million lines to replay, to rebuild a single number. REWRITING replaces the
// history with the SHORTEST log that produces the current data: one command
// per key (a few for big collections).
//
//	before:  SET a 1 / INCR a / INCR a / DEL b / SET b 5 / SET c x EX 60 ...
//	after:   SET a 3 / SET b 5 / SET c x PXAT 1790000000000
//
// The new log is built in a temporary file and then moved over the old one with
// a rename, which is atomic: after a crash you have either the complete old log
// or the complete new one, never a mixture.

// rewriteChunk is the most elements put in one generated command. A list with
// a million elements becomes many RPUSH commands instead of one gigantic one.
const rewriteChunk = 64

// Snapshot describes the whole store as a list of commands that rebuild it.
// Each command is an argument list, ready to be written to the log.
//
// It holds the store lock only while collecting (Range runs under the lock), and
// the byte slices it returns are shared with the store, which is safe because
// stored bytes are immutable.
func Snapshot(st store.Store) [][][]byte {
	var cmds [][][]byte
	st.Range(func(key string, e store.Entry, expiresAt time.Time) bool {
		cmds = appendEntry(cmds, key, e, expiresAt)
		return true
	})
	return cmds
}

// appendEntry adds the commands that recreate one key (value plus its TTL).
func appendEntry(cmds [][][]byte, key string, e store.Entry, expiresAt time.Time) [][][]byte {
	k := []byte(key)

	switch e.Kind {
	case store.KindString:
		v, ok := e.Str()
		if !ok {
			return cmds
		}
		cmd := [][]byte{[]byte("SET"), k, v}
		if !expiresAt.IsZero() {
			// SET can carry the deadline itself: one command, atomic.
			cmd = append(cmd, []byte("PXAT"), ms(expiresAt))
		}
		return append(cmds, cmd)

	case store.KindList:
		l, ok := e.List()
		if !ok {
			return cmds
		}
		var chunk [][]byte
		l.Each(func(v []byte) bool {
			chunk = append(chunk, v)
			if len(chunk) == rewriteChunk {
				cmds = append(cmds, withHead("RPUSH", k, chunk))
				chunk = nil
			}
			return true
		})
		if len(chunk) > 0 {
			cmds = append(cmds, withHead("RPUSH", k, chunk))
		}

	case store.KindHash:
		h, ok := e.Hash()
		if !ok {
			return cmds
		}
		fields := make([]string, 0, h.Len())
		h.Each(func(f string, _ []byte) bool { fields = append(fields, f); return true })
		sort.Strings(fields) // a stable file is easier to diff and to test
		for start := 0; start < len(fields); start += rewriteChunk {
			end := min(start+rewriteChunk, len(fields))
			var pairs [][]byte
			for _, f := range fields[start:end] {
				v, _ := h.Get(f)
				pairs = append(pairs, []byte(f), v)
			}
			cmds = append(cmds, withHead("HSET", k, pairs))
		}

	case store.KindZSet:
		z, ok := e.ZSet()
		if !ok {
			return cmds
		}
		var chunk [][]byte
		z.Each(func(member string, score float64) bool {
			// 'g' with precision -1 is the shortest text that parses back to
			// exactly the same float, so no precision is lost.
			chunk = append(chunk, []byte(formatFloat(score)), []byte(member))
			if len(chunk) == 2*rewriteChunk {
				cmds = append(cmds, withHead("ZADD", k, chunk))
				chunk = nil
			}
			return true
		})
		if len(chunk) > 0 {
			cmds = append(cmds, withHead("ZADD", k, chunk))
		}

	default:
		return cmds
	}

	// Collections cannot carry a deadline in their creating command, so the TTL
	// follows as a separate absolute-time command.
	if !expiresAt.IsZero() {
		cmds = append(cmds, [][]byte{[]byte("PEXPIREAT"), k, ms(expiresAt)})
	}
	return cmds
}

// withHead builds [name, key, items...].
func withHead(name string, key []byte, items [][]byte) [][]byte {
	cmd := make([][]byte, 0, 2+len(items))
	cmd = append(cmd, []byte(name), key)
	return append(cmd, items...)
}

// ms renders a time as unix milliseconds, the unit of PXAT and PEXPIREAT.
func ms(t time.Time) []byte { return strconv.AppendInt(nil, t.UnixMilli(), 10) }

// formatFloat renders a score so that ParseFloat gives back the identical value.
func formatFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// Rewrite replaces the log file with a compact snapshot of st.
//
// The caller MUST make sure no write command is running or can start while
// Rewrite executes (the registry does this: BGREWRITEAOF holds its write lock).
// Otherwise a command could change the store after the snapshot was taken but
// be appended to the OLD file, and then vanish when the files are swapped; or be
// applied by the snapshot AND logged again, which would double an INCR.
//
// Steps:
//  1. snapshot the store;
//  2. write the snapshot to "<path>.rewrite.tmp" and fsync it;
//  3. close the current log and rename the temporary file over it;
//  4. reopen the log for appending.
//
// If anything fails before the rename, the old log is untouched and the AOF
// keeps working.
func (a *AOF) Rewrite(st store.Store) error {
	cmds := Snapshot(st)

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return errClosed
	}

	tmp := a.opts.Path + ".rewrite.tmp"
	if err := writeSnapshotFile(tmp, cmds); err != nil {
		os.Remove(tmp)
		return err
	}

	// Make everything already in the old log durable, then close it. The file
	// must be closed before the rename: Windows refuses to replace an open file.
	//
	// Exception: if the log has already failed (a.err != nil) its buffered
	// writer is broken and the old file is about to be discarded anyway, so a
	// failed sync or close must not block the rewrite: it is the recovery path.
	healing := a.err != nil
	if err := a.syncLocked(); err != nil && !healing {
		os.Remove(tmp)
		return fmt.Errorf("persistence: sync before rewrite: %w", err)
	}
	if err := a.f.Close(); err != nil && !healing {
		a.f = nil
		os.Remove(tmp)
		return fmt.Errorf("persistence: close before rewrite: %w", err)
	}
	a.f = nil

	renameErr := os.Rename(tmp, a.opts.Path)
	if renameErr != nil {
		os.Remove(tmp)
	} else {
		syncDir(filepath.Dir(a.opts.Path)) // make the rename itself durable
	}

	// Reopen in every case: after a successful rename this is the NEW log;
	// after a failed one it is the old log, so the server can carry on.
	f, openErr := openAppend(a.opts.Path)
	if openErr != nil {
		// The AOF is unusable; a.f stays nil, so Append returns errClosed (the
		// registry then refuses writes) and Close still works. Surface the
		// problem loudly.
		a.fail(openErr)
		return openErr
	}
	// A fresh file has no timestamp marker yet: the next Append writes one.
	a.f, a.w, a.dirty, a.lastTS = f, resp.NewWriter(f), false, 0

	if renameErr != nil {
		return fmt.Errorf("persistence: replace log: %w", renameErr)
	}
	// The new file was built from the in-memory data and fsynced, so it holds
	// everything, including any write that earlier failed to reach the old
	// log. That makes the log trustworthy again: clear a sticky failure.
	if a.err != nil {
		a.log.Info("append-only file rewritten; persistence is healthy again", "path", a.opts.Path)
		a.err = nil
	}
	return nil
}

// writeSnapshotFile writes the commands to path as RESP arrays and fsyncs.
func writeSnapshotFile(path string, cmds [][][]byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("persistence: create %s: %w", path, err)
	}
	w := resp.NewWriter(f)
	for _, c := range cmds {
		items := make([]resp.Value, len(c))
		for i, arg := range c {
			items[i] = resp.Bulk(arg)
		}
		if err := w.WriteValue(resp.Array(items...)); err != nil {
			f.Close()
			return fmt.Errorf("persistence: write snapshot: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return fmt.Errorf("persistence: write snapshot: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("persistence: sync snapshot: %w", err)
	}
	return f.Close()
}

// syncDir fsyncs a directory so a rename inside it survives a power cut. It is
// best effort: some platforms (Windows) cannot sync a directory, and the
// rename has already succeeded, so errors are ignored.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

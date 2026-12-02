package persistence

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"red/internal/resp"
)

// ErrCorrupt means the log contains something that is not a valid command in
// the MIDDLE of the file (as opposed to a half written command at the very end,
// which Replay repairs). The server refuses to start rather than silently
// dropping data after the damage.
var ErrCorrupt = errors.New("persistence: corrupt append-only file")

// Stats describes what Replay did.
type Stats struct {
	// Commands is how many commands were passed to exec.
	Commands int
	// ValidBytes is the length of the good part of the file.
	ValidBytes int64
	// Truncated reports that bytes after ValidBytes were cut off the file.
	Truncated bool
	// DroppedTx reports that the file ended inside a MULTI ... EXEC block
	// (the server died while writing a transaction), and that unfinished block
	// was removed so it can never be half applied.
	DroppedTx bool
}

// Replay reads the log at path and calls exec for every command, in order. It
// is how the database is rebuilt at startup.
//
// What it does about the different endings a file can have:
//
//	file does not exist     fresh start: returns zero Stats, no error
//	ends cleanly            normal
//	ends in a half written  the last command was cut off by a crash. It was
//	command                 never acknowledged as durable, so it is removed
//	                        (the file is truncated to the last good byte).
//	ends inside MULTI/EXEC  the unfinished block is removed, so a transaction
//	                        is applied entirely or not at all.
//	garbage in the middle   returns ErrCorrupt; nothing is modified.
//
// exec must apply the command to the store WITHOUT logging it again: use a
// registry that has no write hook (see package engine). It also receives the
// AOFTIME marker entries (see AOF.Append); those are not commands. exec should
// move its clock to the time they carry and not run them. exec receives MULTI, the
// queued commands and EXEC like any other commands, so the registry's own
// transaction code handles blocks.
func Replay(path string, exec func(args [][]byte)) (Stats, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Stats{}, nil
	}
	if err != nil {
		return Stats{}, fmt.Errorf("persistence: open %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return Stats{}, err
	}

	cr := &countingReader{r: f}
	rd := resp.NewReader(cr)

	var st Stats
	inTx := false     // are we between a MULTI and its EXEC?
	var txStart int64 // where that MULTI began (where to cut if it never finishes)

readLoop:
	for {
		v, err := rd.ReadValue()
		switch {
		case err == nil:
			// fall through to handle the command below
		case errors.Is(err, io.EOF):
			break readLoop // a clean end, exactly at a command boundary
		case errors.Is(err, io.ErrUnexpectedEOF):
			// The last command is incomplete. ValidBytes still points at the
			// end of the previous good command, so the generic "cut the file
			// to ValidBytes" rule below removes the fragment.
			break readLoop
		default:
			f.Close()
			return st, fmt.Errorf("%w: after byte %d: %v", ErrCorrupt, st.ValidBytes, err)
		}

		args, convErr := v.ToBulkArray()
		if convErr != nil || len(args) == 0 {
			f.Close()
			return st, fmt.Errorf("%w: the entry after byte %d is not a command", ErrCorrupt, st.ValidBytes)
		}

		// Time markers are passed to exec (the engine moves its replay clock)
		// but they are not commands, so they are not counted.
		if _, isMarker := ParseTimeMarker(args); isMarker {
			exec(args)
			st.ValidBytes = cr.n - int64(rd.Buffered())
			continue
		}

		switch {
		case strings.EqualFold(string(args[0]), "multi"):
			inTx, txStart = true, st.ValidBytes
		case strings.EqualFold(string(args[0]), "exec"):
			inTx = false
		}

		exec(args)
		st.Commands++

		// The reader buffers ahead, so the file position is NOT where the last
		// command ended. Bytes taken from the file minus bytes still sitting
		// unread in the reader's buffer is exactly the end of the last command.
		st.ValidBytes = cr.n - int64(rd.Buffered())
	}
	f.Close() // must be closed before truncating (Windows refuses otherwise)

	cut := st.ValidBytes
	if inTx {
		cut, st.DroppedTx = txStart, true
		st.ValidBytes = txStart
	}
	if cut < info.Size() {
		if err := os.Truncate(path, cut); err != nil {
			return st, fmt.Errorf("persistence: truncate %s: %w", path, err)
		}
		st.Truncated = true
	}
	return st, nil
}

// countingReader counts the bytes read through it. Replay needs the count to
// compute where the last complete command ended (see the comment there).
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

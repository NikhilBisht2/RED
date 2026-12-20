package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// Safety limits. A parser that reads from the network must assume the other
// side is hostile or buggy. Every length a client announces is checked against
// one of these BEFORE we trust it.
const (
	MaxBulkSize     = 512 * 1024 * 1024 // largest bulk string (same as real Redis)
	MaxArraySize    = 1024 * 1024       // largest number of elements in one array
	MaxLineLength   = 64 * 1024         // longest header / simple string / inline command line
	MaxNestingDepth = 32                // arrays inside arrays; real commands are flat

	// How much memory we are willing to reserve based only on what the client
	// CLAIMS (not on bytes that actually arrived). See readExactly / readArray.
	bulkDirectLimit    = 64 * 1024
	arrayPreallocLimit = 1024

	// len("-9223372036854775808"): longest valid int64 in text form.
	maxIntLen = 20
)

// ErrProtocol is wrapped by every error caused by malformed input. The server
// should check errors.Is(err, resp.ErrProtocol), reply "-ERR Protocol error"
// and then CLOSE the connection: after a malformed message we no longer know
// where the next message starts, so the stream cannot be trusted.
//
// Errors that are NOT protocol errors:
//
//	io.EOF               the peer closed the connection between two messages (normal)
//	io.ErrUnexpectedEOF  the peer vanished in the middle of a message
//	anything else        a network error from the underlying connection
var ErrProtocol = errors.New("resp: protocol error")

func protocolErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// unexpectedEOF converts io.EOF into io.ErrUnexpectedEOF. Plain io.EOF must
// only be returned when the stream ends cleanly BEFORE a message starts.
func unexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// Reader decodes RESP values from a stream. It is NOT safe for concurrent use:
// give each connection its own Reader.
type Reader struct {
	r *bufio.Reader
}

// NewReader wraps rd in a buffered reader. Buffering matters for two reasons:
//  1. performance: one read() syscall can deliver many small messages;
//  2. pipelining: clients may send many commands back to back. Bytes that
//     belong to the NEXT command simply stay in the buffer until the next
//     ReadValue call, so calling ReadValue in a loop just works.
func NewReader(rd io.Reader) *Reader {
	return &Reader{r: bufio.NewReader(rd)}
}

// Buffered returns how many bytes are already received but not yet parsed.
// The server uses it for pipelining: keep executing commands while
// Buffered() > 0 and only flush the Writer once it drops to 0, so a batch of
// commands is answered with one write() syscall instead of one per command.
func (rd *Reader) Buffered() int {
	return rd.r.Buffered()
}

// ReadValue reads exactly one complete value from the stream.
//
// It blocks until a whole value has arrived. TCP delivers bytes in arbitrary
// chunks (a command can be split across packets), but because the underlying
// bufio.Reader blocks until the bytes we ask for are available, we never see
// half a message. No manual "partial message" state machine is needed.
//
// Returns io.EOF only if the stream ended cleanly before the first byte.
func (rd *Reader) ReadValue() (Value, error) {
	return rd.readValue(0)
}

// readValue parses one value. depth is how many arrays we are inside of
// (0 = top level) and is used to cap nesting, because the function recurses.
func (rd *Reader) readValue(depth int) (Value, error) {
	b, err := rd.r.ReadByte() // the first byte tells us the type
	if err != nil {
		if depth > 0 {
			// We are in the middle of an array; running out of data here
			// is not a clean disconnect.
			err = unexpectedEOF(err)
		}
		return Value{}, err
	}

	switch b {
	case '+': // simple string: +OK\r\n
		line, err := rd.readLine(false)
		if err != nil {
			return Value{}, err
		}
		// string(line) COPIES the bytes. This matters: line points into the
		// bufio buffer, which is overwritten by the next read.
		return SimpleString(string(line)), nil

	case '-': // error: -ERR message\r\n
		line, err := rd.readLine(false)
		if err != nil {
			return Value{}, err
		}
		return Error(string(line)), nil

	case ':': // integer: :1000\r\n
		line, err := rd.readLine(false)
		if err != nil {
			return Value{}, err
		}
		n, err := parseInt(line, "integer")
		if err != nil {
			return Value{}, err
		}
		return Integer(n), nil

	case '$': // bulk string: $5\r\nhello\r\n
		return rd.readBulk()

	case '*': // array: *2\r\n<elem><elem>
		return rd.readArray(depth)

	default:
		// Not a RESP type byte. At the top level this is an "inline command"
		// like the "PING\r\n" you type into telnet or nc.
		if depth > 0 {
			return Value{}, protocolErrorf("unexpected byte %q inside array", b)
		}
		if err := rd.r.UnreadByte(); err != nil { // put the byte back; it is part of the line
			return Value{}, err
		}
		return rd.readInline()
	}
}

// readLine reads up to and including '\n' and returns the line WITHOUT the
// line terminator.
//
//   - Strict mode (allowBareLF=false): the line must end in "\r\n". Used for
//     RESP headers such as "$5\r\n".
//   - Lenient mode (allowBareLF=true): "\n" alone is accepted too. Used for
//     inline commands, because `echo PING | nc host 6379` sends only "\n".
//
// The returned slice points INTO the bufio buffer (zero copy) and is only valid
// until the next read on rd. Callers must convert or copy it before reading again.
//
// Lines longer than MaxLineLength are rejected, otherwise a client could make
// us buffer forever by never sending a newline.
func (rd *Reader) readLine(allowBareLF bool) ([]byte, error) {
	var acc []byte // used only when a line is longer than bufio's buffer
	var line []byte

	for {
		// ReadSlice returns a view into the internal buffer without copying.
		chunk, err := rd.r.ReadSlice('\n')
		if err == nil {
			if acc == nil {
				line = chunk // common case: the whole line was already buffered
			} else {
				acc = append(acc, chunk...)
				line = acc
			}
			break
		}
		if err == bufio.ErrBufferFull {
			// The line is longer than the 4 KB buffer. Save what we have and
			// keep reading, but enforce the limit.
			acc = append(acc, chunk...)
			if len(acc) > MaxLineLength {
				return nil, protocolErrorf("line longer than %d bytes", MaxLineLength)
			}
			continue
		}
		// Any other error (EOF, network). EOF here means the line was cut off.
		return nil, unexpectedEOF(err)
	}

	if len(line) > MaxLineLength {
		return nil, protocolErrorf("line longer than %d bytes", MaxLineLength)
	}

	line = line[:len(line)-1] // drop '\n'
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1] // drop '\r'
	} else if !allowBareLF {
		return nil, protocolErrorf("line not terminated by \\r\\n")
	}
	return line, nil
}

// parseInt parses a decimal int64 from a protocol line. what names the field
// for error messages. It is stricter than strconv alone: no leading '+'
// (real Redis rejects it) and a length cap so garbage can't produce a huge
// error message.
func parseInt(b []byte, what string) (int64, error) {
	if len(b) == 0 || len(b) > maxIntLen || b[0] == '+' {
		return 0, protocolErrorf("invalid %s", what)
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return 0, protocolErrorf("invalid %s %q", what, b)
	}
	return n, nil
}

// readBulk parses a bulk string after the '$' has been consumed:
//
//	$<length>\r\n<length bytes>\r\n
//
// The payload is read by COUNT, not by searching for "\r\n", which is what
// makes bulk strings binary safe (the data may itself contain \r\n).
func (rd *Reader) readBulk() (Value, error) {
	line, err := rd.readLine(false)
	if err != nil {
		return Value{}, err
	}
	length, err := parseInt(line, "bulk string length")
	if err != nil {
		return Value{}, err
	}

	switch {
	case length == -1:
		return NullBulk(), nil // "$-1\r\n" = null, no payload follows
	case length < -1:
		return Value{}, protocolErrorf("negative bulk string length %d", length)
	case length > MaxBulkSize:
		return Value{}, protocolErrorf("bulk string length %d exceeds limit %d", length, MaxBulkSize)
	}

	data, err := rd.readExactly(int(length))
	if err != nil {
		return Value{}, err
	}

	// The payload must be followed by "\r\n". Peek looks at the next two bytes
	// without allocating; Discard then consumes them.
	tail, err := rd.r.Peek(2)
	if err != nil {
		return Value{}, unexpectedEOF(err)
	}
	if tail[0] != '\r' || tail[1] != '\n' {
		return Value{}, protocolErrorf("bulk string not terminated by \\r\\n")
	}
	rd.r.Discard(2)

	return Bulk(data), nil
}

// readExactly reads n bytes, allocating in proportion to the data that
// ACTUALLY ARRIVES rather than the length the client CLAIMED.
//
// Without this, a client sending just "$536870912\r\n" (13 bytes) would make
// us allocate 512 MB up front. A few such connections would exhaust memory.
func (rd *Reader) readExactly(n int) ([]byte, error) {
	if n <= bulkDirectLimit {
		// Small: allocating what was claimed is harmless. make(..., 0) gives a
		// non-nil empty slice, which keeps "empty" distinct from "null".
		buf := make([]byte, n)
		if _, err := io.ReadFull(rd.r, buf); err != nil {
			return nil, unexpectedEOF(err)
		}
		return buf, nil
	}
	// Large: let a bytes.Buffer grow (by doubling) as bytes really come in.
	// If the client lies and disconnects, we only ever held what it sent.
	var bb bytes.Buffer
	if _, err := io.CopyN(&bb, rd.r, int64(n)); err != nil {
		return nil, unexpectedEOF(err)
	}
	return bb.Bytes(), nil
}

// readArray parses an array after the '*' has been consumed:
//
//	*<count>\r\n followed by <count> complete values
func (rd *Reader) readArray(depth int) (Value, error) {
	if depth >= MaxNestingDepth {
		// Each nesting level is a recursive call. Without a cap, a few MB of
		// "*1\r\n*1\r\n..." overflows the goroutine stack, and a Go stack
		// overflow is a fatal crash that recover() cannot catch.
		return Value{}, protocolErrorf("arrays nested deeper than %d", MaxNestingDepth)
	}

	line, err := rd.readLine(false)
	if err != nil {
		return Value{}, err
	}
	count, err := parseInt(line, "array length")
	if err != nil {
		return Value{}, err
	}

	switch {
	case count == -1:
		return NullArray(), nil
	case count < -1:
		return Value{}, protocolErrorf("negative array length %d", count)
	case count > MaxArraySize:
		return Value{}, protocolErrorf("array length %d exceeds limit %d", count, MaxArraySize)
	}

	// Same idea as readExactly: reserve a small capacity and let append grow
	// the slice as elements really arrive. "*1048576\r\n" alone must not cost
	// ~70 MB (a Value is ~72 bytes).
	capHint := int(count)
	if capHint > arrayPreallocLimit {
		capHint = arrayPreallocLimit
	}
	elems := make([]Value, 0, capHint)
	for i := int64(0); i < count; i++ {
		v, err := rd.readValue(depth + 1) // recursion: elements are full values
		if err != nil {
			return Value{}, err
		}
		elems = append(elems, v)
	}
	return Array(elems...), nil
}

// readInline parses a space separated command such as "SET key value\r\n"
// (what you get from telnet / nc) into the same shape a real client would send:
// an array of bulk strings.
//
// Limitations: no quoting or escapes. A blank line yields an EMPTY array;
// the server loop should skip those (real Redis ignores blank lines).
func (rd *Reader) readInline() (Value, error) {
	line, err := rd.readLine(true) // bare "\n" allowed here
	if err != nil {
		return Value{}, err
	}
	fields := bytes.Fields(line) // splits on any run of whitespace
	vals := make([]Value, len(fields))
	for i, f := range fields {
		// f points into the bufio buffer, so COPY it before it is overwritten.
		vals[i] = Bulk(append([]byte(nil), f...))
	}
	return Array(vals...), nil
}

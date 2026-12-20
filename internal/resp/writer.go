package resp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
)

// Writer encodes Values into RESP bytes. It is NOT safe for concurrent use.
//
// Output is buffered: WriteValue only appends to an in-memory buffer, and
// nothing reaches the connection until Flush. That is deliberate. With
// pipelining a client may send 16 commands at once; the server should write
// all 16 replies into the buffer and Flush ONCE (see Reader.Buffered). One
// write() syscall instead of 16 is a big part of redis-benchmark -P throughput.
type Writer struct {
	w       *bufio.Writer
	scratch [32]byte // reused to format numbers without allocating
}

// NewWriter wraps w in a buffered writer.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: bufio.NewWriter(w)}
}

// Flush sends everything buffered so far to the underlying writer.
func (wr *Writer) Flush() error {
	return wr.w.Flush()
}

// WriteValue appends the RESP encoding of v to the buffer.
//
// If it returns an error, a partial value may already be in the buffer, so the
// stream is corrupt. The caller should drop the connection.
func (wr *Writer) WriteValue(v Value) error {
	switch v.Typ {
	case TypeSimpleString:
		return wr.writeLine('+', v.Bytes)

	case TypeError:
		return wr.writeLine('-', v.Bytes)

	case TypeInteger:
		return wr.writeHeader(':', v.Num)

	case TypeBulkString:
		if v.IsNull {
			_, err := wr.w.WriteString("$-1\r\n")
			return err
		}
		// $<length>\r\n<bytes>\r\n   (the payload is written raw: binary safe)
		if err := wr.writeHeader('$', int64(len(v.Bytes))); err != nil {
			return err
		}
		if _, err := wr.w.Write(v.Bytes); err != nil {
			return err
		}
		_, err := wr.w.WriteString("\r\n")
		return err

	case TypeArray:
		if v.IsNull {
			_, err := wr.w.WriteString("*-1\r\n")
			return err
		}
		if err := wr.writeHeader('*', int64(len(v.Array))); err != nil {
			return err
		}
		for i := range v.Array {
			if err := wr.WriteValue(v.Array[i]); err != nil { // recursion for nested arrays
				return err
			}
		}
		return nil

	default:
		// Silently writing nothing would desynchronise the client (it would
		// wait for a reply that never comes). Fail loudly instead.
		return fmt.Errorf("resp: cannot write value of type %s", v.Typ)
	}
}

// writeHeader writes "<prefix><number>\r\n", e.g. "$5\r\n", "*3\r\n", ":42\r\n".
// The bytes are assembled in the reusable scratch array (1 + 20 + 2 <= 32),
// so there is no heap allocation, and go out in a single Write call.
func (wr *Writer) writeHeader(prefix byte, n int64) error {
	buf := append(wr.scratch[:0], prefix)
	buf = strconv.AppendInt(buf, n, 10)
	buf = append(buf, '\r', '\n')
	_, err := wr.w.Write(buf)
	return err
}

// writeLine writes "<prefix><text>\r\n" for simple strings and errors.
//
// These types are terminated by the first "\r\n", so the text itself must not
// contain CR or LF. Error messages often echo client input, e.g.
// "ERR unknown command 'x'". Without sanitizing, a client sending a command
// name containing "\r\n+OK" could forge extra replies. We replace CR and LF
// with spaces. The check is cheap and the copy only happens on the rare bad path.
func (wr *Writer) writeLine(prefix byte, text []byte) error {
	if err := wr.w.WriteByte(prefix); err != nil {
		return err
	}
	if bytes.IndexByte(text, '\r') >= 0 || bytes.IndexByte(text, '\n') >= 0 {
		clean := make([]byte, len(text))
		for i, c := range text {
			if c == '\r' || c == '\n' {
				c = ' '
			}
			clean[i] = c
		}
		text = clean
	}
	if _, err := wr.w.Write(text); err != nil {
		return err
	}
	_, err := wr.w.WriteString("\r\n")
	return err
}

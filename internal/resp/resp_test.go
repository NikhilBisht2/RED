package resp

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

// ---------- helpers ----------

// encode serialises v with the Writer and returns the raw bytes.
func encode(t testing.TB, v Value) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := NewWriter(&buf)
	if err := w.WriteValue(v); err != nil {
		t.Fatalf("WriteValue: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	return buf.Bytes()
}

// allocatedBy reports how many bytes f allocated in total.
func allocatedBy(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// ---------- round trips ----------

func TestRoundTrip(t *testing.T) {
	tests := []Value{
		SimpleString("OK"),
		Error("ERR unknown command"),
		Integer(42),
		Integer(-100),
		Bulk([]byte("hello world")),
		Bulk([]byte("has\r\nnewline")), // binary safety: CRLF inside the payload
		Bulk([]byte{}),                 // empty, NOT null
		NullBulk(),
		NullArray(),
		Array(), // empty, NOT null
		Array(SimpleString("PING")),
		Array(Bulk([]byte("SET")), Bulk([]byte("k")), Bulk([]byte("v"))),
		Array(Array(Integer(1), Integer(2)), Array(Integer(3), Integer(4))),
		Array(NullBulk(), Bulk([]byte("x")), NullArray()),
	}

	for i, val := range tests {
		got, err := NewReader(bytes.NewReader(encode(t, val))).ReadValue()
		if err != nil {
			t.Fatalf("#%d: failed to read: %v", i, err)
		}
		if !reflect.DeepEqual(val, got) {
			t.Errorf("#%d: round trip failed.\nwant: %+v\ngot:  %+v", i, val, got)
		}
	}
}

// A bulk bigger than bulkDirectLimit takes the incremental (bytes.Buffer) path.
func TestRoundTripLargeBulk(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 20000) // 320 KB
	got, err := NewReader(bytes.NewReader(encode(t, Bulk(payload)))).ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes, payload) {
		t.Errorf("large bulk corrupted: got %d bytes, want %d", len(got.Bytes), len(payload))
	}
}

// ---------- writer ----------

func TestWriterExactBytes(t *testing.T) {
	tests := []struct {
		name string
		val  Value
		want string
	}{
		{"simple string", SimpleString("OK"), "+OK\r\n"},
		{"error", Error("ERR x"), "-ERR x\r\n"},
		{"integer", Integer(-5), ":-5\r\n"},
		{"bulk", Bulk([]byte("hi")), "$2\r\nhi\r\n"},
		{"empty bulk", Bulk([]byte{}), "$0\r\n\r\n"},
		{"nil slice is empty, not null", Bulk(nil), "$0\r\n\r\n"},
		{"null bulk", NullBulk(), "$-1\r\n"},
		{"null array", NullArray(), "*-1\r\n"},
		{"empty array", Array(), "*0\r\n"},
		{"nested", Array(Array(Integer(1)), Bulk([]byte("a"))), "*2\r\n*1\r\n:1\r\n$1\r\na\r\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(encode(t, tc.val)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWriterSanitizesCRLF(t *testing.T) {
	got := string(encode(t, Error("ERR bad\r\n+INJECTED")))
	if want := "-ERR bad  +INJECTED\r\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	got = string(encode(t, SimpleString("a\nb")))
	if want := "+a b\r\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestWriterUnknownType(t *testing.T) {
	w := NewWriter(io.Discard)
	if err := w.WriteValue(Value{}); err == nil {
		t.Error("expected an error for a zero Value, got nil")
	}
}

// ---------- reader: valid input ----------

func TestTableReadValid(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected Value
	}{
		{"simple string", "+PONG\r\n", SimpleString("PONG")},
		{"error", "-ERR syntax error\r\n", Error("ERR syntax error")},
		{"integer", ":1000\r\n", Integer(1000)},
		{"negative integer", ":-7\r\n", Integer(-7)},
		{"bulk with embedded CRLF", "$8\r\nabc\r\nxyz\r\n", Bulk([]byte("abc\r\nxyz"))},
		{"empty bulk", "$0\r\n\r\n", Bulk([]byte{})},
		{"null bulk", "$-1\r\n", NullBulk()},
		{"null array", "*-1\r\n", NullArray()},
		{"empty array", "*0\r\n", Array()},
		{"nested array", "*2\r\n*1\r\n:1\r\n$1\r\na\r\n", Array(Array(Integer(1)), Bulk([]byte("a")))},
		{"inline command", "PING\r\n", Array(Bulk([]byte("PING")))},
		{"inline with extra spaces", "SET   a    b\r\n", Array(Bulk([]byte("SET")), Bulk([]byte("a")), Bulk([]byte("b")))},
		{"inline with bare LF (nc / telnet)", "PING\n", Array(Bulk([]byte("PING")))},
		{"blank inline line gives empty array", "\r\n", Array()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewReader(strings.NewReader(tc.input)).ReadValue()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.expected) {
				t.Errorf("got %+v, expected %+v", got, tc.expected)
			}
		})
	}
}

func TestNestingJustWithinLimit(t *testing.T) {
	input := strings.Repeat("*1\r\n", MaxNestingDepth) + ":1\r\n"
	if _, err := NewReader(strings.NewReader(input)).ReadValue(); err != nil {
		t.Fatalf("nesting of exactly %d should be accepted: %v", MaxNestingDepth, err)
	}
}

// ---------- reader: invalid input ----------

// Malformed input must produce an error wrapping ErrProtocol.
func TestProtocolErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"bad integer", ":notanint\r\n"},
		{"empty integer", ":\r\n"},
		{"integer with plus sign", ":+5\r\n"},
		{"integer overflow", ":99999999999999999999\r\n"},
		{"bad bulk length", "$abc\r\n"},
		{"negative bulk length", "$-2\r\n"},
		{"bulk over size limit", "$536870913\r\n"},
		{"missing bulk trailing CRLF", "$5\r\nhelloxx"},
		{"negative array length", "*-5\r\n"},
		{"array over size limit", "*1048577\r\n"},
		{"bare LF in RESP header", "+OK\n"},
		{"inline command inside array", "*1\r\nPING\r\n"},
		{"nesting too deep", strings.Repeat("*1\r\n", MaxNestingDepth+1) + ":1\r\n"},
		{"line too long", "+" + strings.Repeat("a", MaxLineLength+10) + "\r\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewReader(strings.NewReader(tc.input)).ReadValue()
			if !errors.Is(err, ErrProtocol) {
				t.Errorf("expected ErrProtocol, got %v", err)
			}
		})
	}
}

// ---------- reader: EOF semantics ----------

func TestCleanEOF(t *testing.T) {
	_, err := NewReader(strings.NewReader("")).ReadValue()
	if err != io.EOF {
		t.Errorf("empty stream: expected io.EOF, got %v", err)
	}
}

// EOF in the middle of a message is NOT a clean disconnect.
func TestTruncatedInput(t *testing.T) {
	inputs := []string{
		"+OK",            // no line terminator
		":12",            // no line terminator
		"$5\r\nhel",      // payload cut short
		"$3\r\nabc",      // trailing CRLF missing entirely
		"$3\r\nabc\r",    // trailing CRLF cut in half
		"*2\r\n:1\r\n",   // second element missing
		"*2\r\n",         // both elements missing
		"*1\r\n$3\r\nab", // truncated bulk inside an array
	}
	for _, in := range inputs {
		_, err := NewReader(strings.NewReader(in)).ReadValue()
		if err != io.ErrUnexpectedEOF {
			t.Errorf("input %q: expected io.ErrUnexpectedEOF, got %v", in, err)
		}
	}
}

// ---------- reader: memory safety ----------

// A tiny message that CLAIMS a huge payload must not make us allocate it.
func TestHugeClaimsDoNotPreallocate(t *testing.T) {
	const limit = 4 << 20 // 4 MB
	claims := map[string]string{
		"bulk":  "$536870912\r\n",
		"array": "*1048576\r\n",
	}
	for name, input := range claims {
		var err error
		alloc := allocatedBy(func() {
			_, err = NewReader(strings.NewReader(input)).ReadValue()
		})
		if err == nil {
			t.Errorf("%s: expected an error (stream ends before the data), got nil", name)
		}
		if alloc > limit {
			t.Errorf("%s: allocated %d bytes for a %d byte message", name, alloc, len(input))
		}
	}
}

// ---------- reader: streaming behaviour ----------

func TestPipelining(t *testing.T) {
	input := "+OK\r\n-ERR test\r\n:123\r\n*1\r\n$4\r\nPING\r\n"
	r := NewReader(strings.NewReader(input))

	expected := []Value{
		SimpleString("OK"),
		Error("ERR test"),
		Integer(123),
		Array(Bulk([]byte("PING"))),
	}
	for i, exp := range expected {
		got, err := r.ReadValue()
		if err != nil {
			t.Fatalf("#%d: unexpected error: %v", i, err)
		}
		if !reflect.DeepEqual(got, exp) {
			t.Errorf("#%d: got %+v, want %+v", i, got, exp)
		}
	}
	if _, err := r.ReadValue(); err != io.EOF {
		t.Errorf("after the last value expected io.EOF, got %v", err)
	}
}

func TestBuffered(t *testing.T) {
	r := NewReader(strings.NewReader("+A\r\n+B\r\n"))
	if _, err := r.ReadValue(); err != nil {
		t.Fatal(err)
	}
	if r.Buffered() == 0 {
		t.Error("second command is already received, Buffered() should be > 0")
	}
	if _, err := r.ReadValue(); err != nil {
		t.Fatal(err)
	}
	if r.Buffered() != 0 {
		t.Errorf("everything consumed, Buffered() = %d", r.Buffered())
	}
}

// The data arrives one byte at a time (worst case TCP fragmentation).
func TestFragmentedInput(t *testing.T) {
	data := "*3\r\n$3\r\nSET\r\n$3\r\nfoo\r\n$3\r\nbar\r\n"
	r := NewReader(iotest.OneByteReader(strings.NewReader(data)))

	got, err := r.ReadValue()
	if err != nil {
		t.Fatalf("unexpected error with fragmented input: %v", err)
	}
	expected := Array(Bulk([]byte("SET")), Bulk([]byte("foo")), Bulk([]byte("bar")))
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("got %+v, expected %+v", got, expected)
	}
}

// Line longer than bufio's 4 KB buffer but within MaxLineLength.
func TestLongLineWithinLimit(t *testing.T) {
	text := strings.Repeat("a", 10000)
	got, err := NewReader(strings.NewReader("+" + text + "\r\n")).ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Bytes) != text {
		t.Errorf("long simple string corrupted (got %d bytes)", len(got.Bytes))
	}
}

// ---------- Value helpers ----------

func TestNullVsEmpty(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.WriteValue(NullBulk())
	w.WriteValue(Bulk([]byte("")))
	w.Flush()

	r := NewReader(&buf)
	v1, err := r.ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if !v1.IsNull || v1.Bytes != nil {
		t.Errorf("expected null bulk, got %+v", v1)
	}
	v2, err := r.ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if v2.IsNull || v2.Bytes == nil || len(v2.Bytes) != 0 {
		t.Errorf("expected empty non-null bulk, got %+v", v2)
	}
}

func TestBulkNilIsEmptyNotNull(t *testing.T) {
	v := Bulk(nil)
	if v.IsNull || v.Bytes == nil {
		t.Errorf("Bulk(nil) must be an empty, non-null bulk, got %+v", v)
	}
}

func TestToBulkArray(t *testing.T) {
	args, err := Array(Bulk([]byte("SET")), Bulk([]byte("k"))).ToBulkArray()
	if err != nil || len(args) != 2 || string(args[0]) != "SET" || string(args[1]) != "k" {
		t.Errorf("unexpected result %q, %v", args, err)
	}
	for name, v := range map[string]Value{
		"not an array":     SimpleString("x"),
		"non-bulk element": Array(Integer(1)),
		"null element":     Array(NullBulk()),
	} {
		if _, err := v.ToBulkArray(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// ---------- fuzzing ----------

// Run with: go test -fuzz=FuzzReadValue -fuzztime=30s
//
// Property 1: the parser never panics, hangs or over-allocates on any input.
// Property 2: whatever it accepts can be written and re-read, and the second
// encoding is byte-for-byte identical (the codec is stable).
func FuzzReadValue(f *testing.F) {
	f.Add([]byte("+OK\r\n"))
	f.Add([]byte("-ERR msg\r\n"))
	f.Add([]byte(":42\r\n"))
	f.Add([]byte("$5\r\nhello\r\n"))
	f.Add([]byte("*2\r\n$3\r\nGET\r\n$3\r\nfoo\r\n"))
	f.Add([]byte("PING\r\n"))
	f.Add([]byte("$-1\r\n"))
	f.Add([]byte("*-1\r\n"))
	f.Add([]byte("$536870912\r\n"))
	f.Add([]byte("*1048576\r\n"))
	f.Add([]byte("*1\r\n*1\r\n*1\r\n:1\r\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := NewReader(bytes.NewReader(data)).ReadValue()
		if err != nil {
			return // rejecting input is fine; crashing is not
		}
		first := encode(t, v)
		v2, err := NewReader(bytes.NewReader(first)).ReadValue()
		if err != nil {
			t.Fatalf("accepted %q but could not re-read its own encoding %q: %v", data, first, err)
		}
		if second := encode(t, v2); !bytes.Equal(first, second) {
			t.Fatalf("encoding not stable:\nfirst:  %q\nsecond: %q", first, second)
		}
	})
}

// ---------- benchmarks ----------

// loopReader serves the same bytes forever, so a benchmark can reuse ONE
// Reader. (Creating a Reader per iteration would mostly measure the 4 KB
// buffer allocation, not the parser.)
type loopReader struct {
	data []byte
	pos  int
}

func (l *loopReader) Read(p []byte) (int, error) {
	n := copy(p, l.data[l.pos:])
	l.pos = (l.pos + n) % len(l.data)
	return n, nil
}

func BenchmarkSetCommandParsing(b *testing.B) {
	raw := []byte("*3\r\n$3\r\nSET\r\n$5\r\nmykey\r\n$7\r\nmyvalue\r\n")
	r := NewReader(&loopReader{data: raw})
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.ReadValue(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSetCommandWriting(b *testing.B) {
	val := Array(Bulk([]byte("SET")), Bulk([]byte("mykey")), Bulk([]byte("myvalue")))
	w := NewWriter(io.Discard)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := w.WriteValue(val); err != nil {
			b.Fatal(err)
		}
		if err := w.Flush(); err != nil {
			b.Fatal(err)
		}
	}
}

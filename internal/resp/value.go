// Package resp implements encoding and decoding of RESP2, the wire protocol
// spoken by Redis clients (redis-cli, redis-benchmark, client libraries).
//
// The package is deliberately self-contained: it knows nothing about Redis
// commands, storage or networking. It only converts
//
//	bytes on a stream  <-->  Value (a Go struct)
//
// File layout:
//
//	value.go   the Value data model and its constructors   (this file)
//	reader.go  bytes  -> Value   (parser, with safety limits)
//	writer.go  Value  -> bytes   (serializer)
package resp

import "fmt"

// Type identifies which of the five RESP2 data types a Value holds.
//
// The numeric value of each constant is the actual first byte used on the
// wire, so the writer can emit it directly and the reader can switch on it.
//
// NOTE: the constants are prefixed with "Type" because the constructors below
// (SimpleString, Error, Integer, Array) need those plain names. Go does not
// allow a constant and a function with the same name in one package.
type Type byte

const (
	TypeSimpleString Type = '+' // +OK\r\n
	TypeError        Type = '-' // -ERR something went wrong\r\n
	TypeInteger      Type = ':' // :1000\r\n
	TypeBulkString   Type = '$' // $5\r\nhello\r\n   (binary safe, length prefixed)
	TypeArray        Type = '*' // *2\r\n<elem1><elem2>
)

// String makes Type print nicely in error messages and test failures.
func (t Type) String() string {
	switch t {
	case TypeSimpleString:
		return "SimpleString"
	case TypeError:
		return "Error"
	case TypeInteger:
		return "Integer"
	case TypeBulkString:
		return "BulkString"
	case TypeArray:
		return "Array"
	default:
		return fmt.Sprintf("Unknown(%d)", byte(t))
	}
}

// Value is one RESP message. Only the fields relevant to Typ are meaningful:
//
//	TypeSimpleString, TypeError  -> Bytes
//	TypeInteger                  -> Num
//	TypeBulkString               -> Bytes (or IsNull)
//	TypeArray                    -> Array (or IsNull)
//
// Always build Values with the constructors below instead of struct literals.
// They guarantee the invariants the reader and the tests rely on.
type Value struct {
	Typ    Type
	Bytes  []byte  // payload of strings, errors and bulk strings (binary safe)
	Num    int64   // payload of integers
	Array  []Value // elements of an array (arrays may nest)
	IsNull bool    // true for the null bulk string ($-1) and the null array (*-1)
}

// SimpleString builds a "+text\r\n" reply, e.g. SimpleString("OK").
// It must not contain CR or LF; the writer replaces them with spaces so a
// reply can never break out of its own line.
func SimpleString(s string) Value {
	return Value{Typ: TypeSimpleString, Bytes: []byte(s)}
}

// Error builds a "-text\r\n" reply, e.g. Error("ERR unknown command 'foo'").
// Error messages often echo client input, which is why the writer sanitizes
// CR/LF (otherwise a client could inject fake replies into the stream).
func Error(msg string) Value {
	return Value{Typ: TypeError, Bytes: []byte(msg)}
}

// Integer builds a ":42\r\n" reply.
func Integer(n int64) Value {
	return Value{Typ: TypeInteger, Num: n}
}

// Bulk builds a bulk string from raw bytes.
//
// Design decision: Bulk NEVER produces a null. A nil slice becomes an EMPTY
// bulk string ("$0\r\n\r\n"). To send a null you must explicitly call
// NullBulk(). This prevents a classic bug where a missing/empty value coming
// from the store (a nil slice) silently turns into "$-1" (key does not exist).
func Bulk(b []byte) Value {
	if b == nil {
		b = []byte{} // normalise: non-nil and empty, same shape the reader produces
	}
	return Value{Typ: TypeBulkString, Bytes: b}
}

// NullBulk is the RESP2 "nil" reply ("$-1\r\n"), e.g. GET on a missing key.
func NullBulk() Value {
	return Value{Typ: TypeBulkString, IsNull: true}
}

// Null is the general-purpose null. RESP2 uses the null bulk string for it.
func Null() Value {
	return NullBulk()
}

// NullArray is the null array ("*-1\r\n"). It is different from an empty
// array ("*0\r\n"): e.g. a blocked/timed-out BLPOP returns the null array.
func NullArray() Value {
	return Value{Typ: TypeArray, IsNull: true}
}

// Array builds an array of values. Array() with no arguments is the EMPTY
// array ("*0\r\n"), not the null array.
func Array(vs ...Value) Value {
	if vs == nil {
		// Calling Array() gives vs == nil. Normalise to a non-nil empty slice
		// so it is identical to what the reader returns for "*0\r\n"
		// (reflect.DeepEqual treats nil and empty slices as different).
		vs = []Value{}
	}
	return Value{Typ: TypeArray, Array: vs}
}

// ToBulkArray converts a client command into raw arguments.
// Clients send every command as an array of bulk strings, e.g.
//
//	*3\r\n$3\r\nSET\r\n$3\r\nkey\r\n$5\r\nvalue\r\n  ->  [][]byte{"SET","key","value"}
//
// It returns an error if v is not an array, or if any element is not a
// (non-null) bulk string.
func (v Value) ToBulkArray() ([][]byte, error) {
	if v.Typ != TypeArray {
		return nil, fmt.Errorf("resp: expected array type, got %s", v.Typ)
	}
	if v.IsNull {
		return nil, nil
	}
	result := make([][]byte, len(v.Array))
	for i, item := range v.Array {
		if item.Typ != TypeBulkString || item.IsNull {
			return nil, fmt.Errorf("resp: expected non-null bulk string at index %d, got %s", i, item.Typ)
		}
		result[i] = item.Bytes
	}
	return result, nil
}

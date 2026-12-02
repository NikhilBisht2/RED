package command

import (
	"time"

	"red/internal/ds"
	"red/internal/resp"
	"red/internal/store"
)

// This file removes the repetition from the list, hash and sorted set
// commands. Every one of them needs the same ceremony:
//
//  1. look the key up and, if it exists, check it holds the RIGHT type
//     (otherwise WRONGTYPE);
//  2. if the key is missing, behave as if the collection were empty (and, for
//     commands that add things, create it);
//  3. run the command's own logic on the collection;
//  4. delete the key if the collection ended up empty, because Redis never
//     keeps empty lists, hashes or sets;
//  5. do all of it atomically, inside store.Update.
//
// Only step 3 differs between LPUSH and LRANGE, so only step 3 is written per
// command. The rest lives here, once, using GENERICS: updateTyped works for any
// collection type T that has a Len method (*ds.List, *ds.Hash, *ds.ZSet).

// collection is the constraint on T: anything that can report its size. It is
// a "type constraint", an interface used to limit which types a generic
// function accepts.
type collection interface{ Len() int }

// typeOps tells updateTyped how to handle one concrete collection type.
type typeOps[T collection] struct {
	get    func(store.Entry) (T, bool) // extract T from an Entry (ok=false: wrong kind)
	create func() T                    // build a new empty T
	wrap   func(T) store.Entry         // put a T into an Entry
}

// One typeOps value per supported type. They are made from functions that
// already exist: store.Entry.List is a METHOD EXPRESSION, a method used as an
// ordinary function whose first parameter is the receiver.
var (
	listOps = typeOps[*ds.List]{get: store.Entry.List, create: ds.NewList, wrap: store.NewList}
	hashOps = typeOps[*ds.Hash]{get: store.Entry.Hash, create: ds.NewHash, wrap: store.NewHash}
	zsetOps = typeOps[*ds.ZSet]{get: store.Entry.ZSet, create: ds.NewZSet, wrap: store.NewZSet}
)

// updateTyped runs fn on the collection stored at key, atomically, and returns
// the reply fn produced (or an error reply such as WRONGTYPE).
//
// What fn receives:
//
//   - the real collection if the key exists;
//   - a fresh EMPTY collection if it does not. That lets one function serve
//     "add to it" (LPUSH creates the list) and "read it" (LLEN of a missing key
//     is 0) without special cases.
//
// What happens afterwards, based on the size of the collection:
//
//	key existed, now empty      the key is removed (Redis never stores empty collections)
//	key was missing, still empty nothing is stored (it was only a read)
//	key was missing, now filled  the new collection is stored, with no TTL
//	key existed, still filled    nothing to do: fn changed it in place and the TTL is untouched
//
// Rules for fn:
//   - validate arguments BEFORE changing the collection. If fn returns an error
//     reply after it already changed something, the change stays (nothing is
//     rolled back).
//   - it runs while the store lock is held: keep it short and never call the
//     store from inside it.
//   - do not keep the collection after returning.
func updateTyped[T collection](st store.Store, key string, ops typeOps[T], fn func(v T) resp.Value) resp.Value {
	var reply resp.Value
	err := st.Update(key, func(cur store.Entry, exists bool) (store.Entry, store.Action, time.Time, error) {
		var v T
		if exists {
			var ok bool
			if v, ok = ops.get(cur); !ok {
				return store.Entry{}, store.NoChange, time.Time{}, store.ErrWrongType
			}
		} else {
			v = ops.create()
		}

		reply = fn(v)

		switch {
		case v.Len() == 0 && exists:
			return store.Entry{}, store.Remove, time.Time{}, nil
		case v.Len() == 0:
			return store.Entry{}, store.NoChange, time.Time{}, nil
		case !exists:
			return ops.wrap(v), store.Write, time.Time{}, nil
		default:
			return store.Entry{}, store.NoChange, time.Time{}, nil
		}
	})
	if err != nil {
		return errReply(err)
	}
	return reply
}

// bulkArray turns a slice of byte slices into an array reply of bulk strings.
// An empty or nil input gives the EMPTY array ("*0"), not a null.
func bulkArray(items [][]byte) resp.Value {
	vals := make([]resp.Value, len(items))
	for i, it := range items {
		vals[i] = resp.Bulk(it)
	}
	return resp.Array(vals...)
}

// parseIndex parses an index argument (LRANGE start, LINDEX index ...). It
// accepts any int64 Redis accepts and converts it to int. On a 64-bit machine
// that is lossless; on a 32-bit one the value is clamped instead of wrapping.
func parseIndex(b []byte) (int, bool) {
	n, ok := parseInt(b)
	if !ok {
		return 0, false
	}
	const maxInt = int64(^uint(0) >> 1)
	if n > maxInt {
		n = maxInt
	} else if n < -maxInt-1 {
		n = -maxInt - 1
	}
	return int(n), true
}

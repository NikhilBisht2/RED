package ds

import "math"

// List is a doubly linked list of byte strings: the value behind the Redis
// list commands.
//
// Why a linked list?
//   - LPUSH/RPUSH/LPOP/RPOP, the operations that matter most, are O(1) at
//     both ends. A slice would make pushing or popping at the FRONT O(n).
//   - The price is indexing: LINDEX i has to walk the chain. node() walks from
//     whichever end is closer, so the worst case is n/2 steps.
//
// Real Redis uses a "quicklist" (a linked list of compact arrays) to also be
// cache friendly. A plain linked list is the same idea without that
// optimisation and is much easier to read.
//
// The zero value is NOT ready to use; call NewList.
type List struct {
	head *listNode // first element, nil when empty
	tail *listNode // last element, nil when empty
	n    int       // number of elements, kept so Len is O(1)
}

// listNode is one element and its two neighbours.
type listNode struct {
	val        []byte
	prev, next *listNode
}

// NewList returns an empty list.
func NewList() *List { return &List{} }

// Len returns the number of elements. O(1).
func (l *List) Len() int { return l.n }

// PushFront adds v before the first element.
func (l *List) PushFront(v []byte) {
	nd := &listNode{val: v, next: l.head}
	if l.head != nil {
		l.head.prev = nd
	} else {
		l.tail = nd // the list was empty: the new node is both ends
	}
	l.head = nd
	l.n++
}

// PushBack adds v after the last element.
func (l *List) PushBack(v []byte) {
	nd := &listNode{val: v, prev: l.tail}
	if l.tail != nil {
		l.tail.next = nd
	} else {
		l.head = nd
	}
	l.tail = nd
	l.n++
}

// PopFront removes and returns the first element. ok is false if the list is
// empty.
func (l *List) PopFront() (v []byte, ok bool) {
	if l.head == nil {
		return nil, false
	}
	nd := l.head
	l.unlink(nd)
	return nd.val, true
}

// PopBack removes and returns the last element. ok is false if the list is
// empty.
func (l *List) PopBack() (v []byte, ok bool) {
	if l.tail == nil {
		return nil, false
	}
	nd := l.tail
	l.unlink(nd)
	return nd.val, true
}

// unlink removes nd from the chain and fixes head, tail and the count. It is
// the single place where nodes are removed, so the bookkeeping cannot drift.
func (l *List) unlink(nd *listNode) {
	if nd.prev != nil {
		nd.prev.next = nd.next
	} else {
		l.head = nd.next // nd was the head
	}
	if nd.next != nil {
		nd.next.prev = nd.prev
	} else {
		l.tail = nd.prev // nd was the tail
	}
	// Cut the node's own links so a stale pointer to it cannot keep the rest
	// of the list alive (helps the garbage collector, and catches bugs early).
	nd.prev, nd.next = nil, nil
	l.n--
}

// resolve turns an index that may be negative into a real one.
// -1 is the last element, -2 the one before it, and so on. ok is false when
// the index is outside the list.
func (l *List) resolve(i int) (int, bool) {
	if i < 0 {
		i += l.n
	}
	return i, i >= 0 && i < l.n
}

// node returns the i-th node (0-based). i MUST already be valid. It walks from
// the nearer end of the list.
func (l *List) node(i int) *listNode {
	if i < l.n/2 {
		nd := l.head
		for ; i > 0; i-- {
			nd = nd.next
		}
		return nd
	}
	nd := l.tail
	for i = l.n - 1 - i; i > 0; i-- {
		nd = nd.prev
	}
	return nd
}

// Index returns the element at index i (negative counts from the end).
func (l *List) Index(i int) (v []byte, ok bool) {
	i, ok = l.resolve(i)
	if !ok {
		return nil, false
	}
	return l.node(i).val, true
}

// Set replaces the element at index i. It returns false if i is out of range.
func (l *List) Set(i int, v []byte) bool {
	i, ok := l.resolve(i)
	if !ok {
		return false
	}
	l.node(i).val = v // replace the slice, never modify the old bytes
	return true
}

// Range returns the elements from index start to stop INCLUSIVE, with the
// forgiving Redis rules described in NormalizeRange. The returned slice is
// new, but it shares the element bytes with the list (they are immutable).
func (l *List) Range(start, stop int) [][]byte {
	from, to, ok := NormalizeRange(start, stop, l.n)
	if !ok {
		return nil
	}
	out := make([][]byte, 0, to-from+1)
	for nd, i := l.node(from), from; i <= to; nd, i = nd.next, i+1 {
		out = append(out, nd.val)
	}
	return out
}

// Trim keeps only the elements in [start, stop] and removes the rest. A range
// that selects nothing empties the list.
func (l *List) Trim(start, stop int) {
	from, to, ok := NormalizeRange(start, stop, l.n)
	if !ok {
		*l = List{} // drop everything
		return
	}
	for dropFront := from; dropFront > 0; dropFront-- {
		l.PopFront()
	}
	// After removing `from` elements at the front, the element that was at
	// index `to` is now at index to-from, so this many remain at the back.
	for dropBack := l.n - (to - from + 1); dropBack > 0; dropBack-- {
		l.PopBack()
	}
}

// Remove deletes elements equal to v and returns how many it removed:
//
//	count > 0  remove up to count matches, scanning from the head
//	count < 0  remove up to -count matches, scanning from the tail
//	count == 0 remove every match
func (l *List) Remove(count int, v []byte) int {
	limit := count
	if limit == math.MinInt {
		limit = math.MaxInt // -MinInt overflows back to MinInt; clamp: "remove all" either way
	} else if limit < 0 {
		limit = -limit
	}
	removed := 0
	if count >= 0 {
		for nd := l.head; nd != nil && (limit == 0 || removed < limit); {
			next := nd.next // save it: unlink clears nd.next
			if string(nd.val) == string(v) {
				l.unlink(nd)
				removed++
			}
			nd = next
		}
		return removed
	}
	for nd := l.tail; nd != nil && removed < limit; {
		prev := nd.prev
		if string(nd.val) == string(v) {
			l.unlink(nd)
			removed++
		}
		nd = prev
	}
	return removed
}

// Each calls fn for every element from first to last, until fn returns false.
// fn must not change the list. Used by the AOF rewrite.
func (l *List) Each(fn func(v []byte) bool) {
	for nd := l.head; nd != nil; nd = nd.next {
		if !fn(nd.val) {
			return
		}
	}
}

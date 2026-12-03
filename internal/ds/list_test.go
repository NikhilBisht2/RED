package ds

import (
	"fmt"
	"math"
	"reflect"
	"testing"
)

// strs converts a list of byte slices to strings so failures print readably.
func strs(bs [][]byte) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = string(b)
	}
	return out
}

// listOf builds a list from the given strings, in order (first = head).
func listOf(vals ...string) *List {
	l := NewList()
	for _, v := range vals {
		l.PushBack([]byte(v))
	}
	return l
}

// contents reads the whole list through Range, the public way.
func contents(l *List) []string { return strs(l.Range(0, -1)) }

// checkLinks walks the list in both directions and verifies the invariants
// every method must preserve: head/tail are consistent, prev and next agree,
// and n equals the real number of nodes.
func checkLinks(t *testing.T, l *List) {
	t.Helper()
	count := 0
	var last *listNode
	for nd := l.head; nd != nil; nd = nd.next {
		if nd.prev != last {
			t.Fatalf("node %d: prev pointer does not match the previous node", count)
		}
		last = nd
		count++
	}
	if last != l.tail {
		t.Fatalf("tail is not the last node reached from head")
	}
	if count != l.n {
		t.Fatalf("n = %d but the list really has %d nodes", l.n, count)
	}
	if (l.head == nil) != (l.tail == nil) {
		t.Fatalf("head and tail disagree about emptiness")
	}
}

func TestNormalizeRange(t *testing.T) {
	tests := []struct {
		start, stop, n int
		from, to       int
		ok             bool
	}{
		{0, -1, 5, 0, 4, true},   // everything
		{-2, -1, 5, 3, 4, true},  // last two
		{3, 100, 5, 3, 4, true},  // stop clamped
		{-100, 2, 5, 0, 2, true}, // start clamped
		{4, 1, 5, 0, 0, false},   // start after stop
		{5, 9, 5, 0, 0, false},   // start past the end
		{0, 0, 0, 0, 0, false},   // empty collection
		{-1, -1, 1, 0, 0, true},  // single element
		{2, -4, 5, 0, 0, false},  // stop resolves to 1, before start 2
	}
	for _, tc := range tests {
		from, to, ok := NormalizeRange(tc.start, tc.stop, tc.n)
		if ok != tc.ok || (ok && (from != tc.from || to != tc.to)) {
			t.Errorf("NormalizeRange(%d,%d,%d) = %d,%d,%v; want %d,%d,%v",
				tc.start, tc.stop, tc.n, from, to, ok, tc.from, tc.to, tc.ok)
		}
	}
}

func TestListPushPop(t *testing.T) {
	l := NewList()
	if _, ok := l.PopFront(); ok {
		t.Fatal("PopFront on an empty list must report false")
	}
	if _, ok := l.PopBack(); ok {
		t.Fatal("PopBack on an empty list must report false")
	}

	l.PushBack([]byte("b"))
	l.PushFront([]byte("a"))
	l.PushBack([]byte("c"))
	checkLinks(t, l)
	if got := contents(l); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("contents = %v", got)
	}
	if l.Len() != 3 {
		t.Fatalf("Len = %d", l.Len())
	}

	if v, _ := l.PopFront(); string(v) != "a" {
		t.Errorf("PopFront = %q", v)
	}
	if v, _ := l.PopBack(); string(v) != "c" {
		t.Errorf("PopBack = %q", v)
	}
	checkLinks(t, l)
	if v, _ := l.PopBack(); string(v) != "b" {
		t.Errorf("last PopBack = %q", v)
	}
	checkLinks(t, l)
	if l.Len() != 0 || l.head != nil || l.tail != nil {
		t.Fatal("a list popped to empty must have no head and no tail")
	}
}

func TestListIndexAndSet(t *testing.T) {
	l := listOf("a", "b", "c", "d", "e")

	for i, want := range []string{"a", "b", "c", "d", "e"} {
		v, ok := l.Index(i)
		if !ok || string(v) != want {
			t.Errorf("Index(%d) = %q,%v; want %q", i, v, ok, want)
		}
	}
	// Negative indexes count from the end.
	if v, _ := l.Index(-1); string(v) != "e" {
		t.Errorf("Index(-1) = %q", v)
	}
	if v, _ := l.Index(-5); string(v) != "a" {
		t.Errorf("Index(-5) = %q", v)
	}
	for _, bad := range []int{5, 100, -6, -100} {
		if _, ok := l.Index(bad); ok {
			t.Errorf("Index(%d) must be out of range", bad)
		}
	}

	if !l.Set(2, []byte("X")) || !l.Set(-1, []byte("Y")) {
		t.Fatal("Set within range must succeed")
	}
	if l.Set(5, []byte("Z")) || l.Set(-6, []byte("Z")) {
		t.Fatal("Set out of range must fail")
	}
	if got := contents(l); !reflect.DeepEqual(got, []string{"a", "b", "X", "d", "Y"}) {
		t.Fatalf("after Set: %v", got)
	}
}

func TestListRange(t *testing.T) {
	l := listOf("a", "b", "c", "d", "e")
	tests := []struct {
		start, stop int
		want        []string
	}{
		{0, -1, []string{"a", "b", "c", "d", "e"}},
		{1, 3, []string{"b", "c", "d"}},
		{-2, -1, []string{"d", "e"}},
		{3, 100, []string{"d", "e"}},
		{-100, 1, []string{"a", "b"}},
		{3, 1, nil},
		{9, 10, nil},
	}
	for _, tc := range tests {
		got := strs(l.Range(tc.start, tc.stop))
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Range(%d,%d) = %v; want %v", tc.start, tc.stop, got, tc.want)
		}
	}
	if got := NewList().Range(0, -1); len(got) != 0 {
		t.Errorf("Range on an empty list = %v", got)
	}
}

func TestListTrim(t *testing.T) {
	tests := []struct {
		start, stop int
		want        []string
	}{
		{1, 3, []string{"b", "c", "d"}},
		{0, 0, []string{"a"}},
		{-2, -1, []string{"d", "e"}},
		{0, -1, []string{"a", "b", "c", "d", "e"}}, // keeps all
		{3, 1, nil}, // empty range clears the list
		{7, 9, nil},
	}
	for _, tc := range tests {
		l := listOf("a", "b", "c", "d", "e")
		l.Trim(tc.start, tc.stop)
		checkLinks(t, l)
		got := contents(l)
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Trim(%d,%d) -> %v; want %v", tc.start, tc.stop, got, tc.want)
		}
	}
}

func TestListRemove(t *testing.T) {
	tests := []struct {
		name  string
		count int
		want  []string
		n     int
	}{
		{"all", 0, []string{"b", "c"}, 3},
		{"first one from head", 1, []string{"b", "a", "c", "a"}, 1},
		{"two from head", 2, []string{"b", "c", "a"}, 2},
		{"last one from tail", -1, []string{"a", "b", "a", "c"}, 1},
		{"more than exist", 10, []string{"b", "c"}, 3},
		{"more than exist from tail", -10, []string{"b", "c"}, 3},
	}
	for _, tc := range tests {
		l := listOf("a", "b", "a", "c", "a")
		n := l.Remove(tc.count, []byte("a"))
		checkLinks(t, l)
		if n != tc.n {
			t.Errorf("%s: removed %d, want %d", tc.name, n, tc.n)
		}
		if got := contents(l); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: contents %v, want %v", tc.name, got, tc.want)
		}
	}
	// A value that is not there removes nothing.
	l := listOf("a", "b")
	if n := l.Remove(0, []byte("zzz")); n != 0 || l.Len() != 2 {
		t.Errorf("removing a missing value: n=%d len=%d", n, l.Len())
	}
}

func TestListEach(t *testing.T) {
	l := listOf("a", "b", "c")
	var seen []string
	l.Each(func(v []byte) bool {
		seen = append(seen, string(v))
		return true
	})
	if !reflect.DeepEqual(seen, []string{"a", "b", "c"}) {
		t.Fatalf("Each saw %v", seen)
	}
	seen = nil
	l.Each(func(v []byte) bool {
		seen = append(seen, string(v))
		return len(seen) < 2 // stop after two
	})
	if len(seen) != 2 {
		t.Fatalf("Each did not stop early: %v", seen)
	}
}

// TestListAgainstSlice runs a long random mix of operations on a List and on a
// plain slice (the "model") and demands that they always agree. Random testing
// finds the edge cases nobody thought to write down.
func TestListAgainstSlice(t *testing.T) {
	l := NewList()
	var model []string
	rng := newTestRand(1)

	for step := 0; step < 5000; step++ {
		v := fmt.Sprintf("v%d", rng.IntN(8)) // few distinct values: Remove finds matches
		switch rng.IntN(7) {
		case 0:
			l.PushFront([]byte(v))
			model = append([]string{v}, model...)
		case 1:
			l.PushBack([]byte(v))
			model = append(model, v)
		case 2:
			got, ok := l.PopFront()
			if ok != (len(model) > 0) {
				t.Fatalf("step %d: PopFront ok=%v with model len %d", step, ok, len(model))
			}
			if ok {
				if string(got) != model[0] {
					t.Fatalf("step %d: PopFront = %q, want %q", step, got, model[0])
				}
				model = model[1:]
			}
		case 3:
			got, ok := l.PopBack()
			if ok != (len(model) > 0) {
				t.Fatalf("step %d: PopBack ok=%v with model len %d", step, ok, len(model))
			}
			if ok {
				if string(got) != model[len(model)-1] {
					t.Fatalf("step %d: PopBack = %q", step, got)
				}
				model = model[:len(model)-1]
			}
		case 4:
			if len(model) > 0 {
				i := rng.IntN(len(model))
				l.Set(i, []byte(v))
				model[i] = v
			}
		case 5:
			count := rng.IntN(5) - 2 // -2..2
			removed := l.Remove(count, []byte(v))
			model, _ = modelRemove(model, count, v, removed)
		case 6:
			if len(model) > 3 && rng.IntN(10) == 0 {
				l.Trim(1, len(model)-2)
				model = model[1 : len(model)-1]
			}
		}
		checkLinks(t, l)
		if got := contents(l); len(got)+len(model) > 0 && !reflect.DeepEqual(got, model) {
			t.Fatalf("step %d: list %v, model %v", step, got, model)
		}
	}
}

// modelRemove is the slice version of List.Remove, written the obvious way so
// it is easy to trust. It also checks the count the list reported.
func modelRemove(model []string, count int, v string, reported int) ([]string, int) {
	limit := count
	if limit < 0 {
		limit = -limit
	}
	out := append([]string(nil), model...)
	removed := 0
	if count >= 0 {
		for i := 0; i < len(out) && (limit == 0 || removed < limit); {
			if out[i] == v {
				out = append(out[:i], out[i+1:]...)
				removed++
			} else {
				i++
			}
		}
	} else {
		for i := len(out) - 1; i >= 0 && removed < limit; i-- {
			if out[i] == v {
				out = append(out[:i], out[i+1:]...)
				removed++
			}
		}
	}
	if removed != reported {
		panic(fmt.Sprintf("List.Remove reported %d, the model removed %d", reported, removed))
	}
	return out, removed
}

// LREM with the smallest possible count used to overflow when negated
// (-MinInt == MinInt), which made the tail scan remove nothing.
func TestListRemoveMinIntCountRemovesAllFromTail(t *testing.T) {
	l := NewList()
	for _, v := range []string{"a", "x", "a", "y", "a"} {
		l.PushBack([]byte(v))
	}
	if got := l.Remove(math.MinInt, []byte("a")); got != 3 {
		t.Fatalf("Remove(MinInt) removed %d, want 3", got)
	}
	if l.Len() != 2 {
		t.Fatalf("len = %d, want 2", l.Len())
	}
}

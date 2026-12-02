package store

import (
	"testing"

	"red/internal/ds"
)

// TestEntryTypedAccessors checks that each constructor and its accessor agree,
// and that an accessor refuses every other kind (the basis of WRONGTYPE).
func TestEntryTypedAccessors(t *testing.T) {
	l, h, z := ds.NewList(), ds.NewHash(), ds.NewZSet()
	entries := map[Kind]Entry{
		KindString: NewString([]byte("s")),
		KindList:   NewList(l),
		KindHash:   NewHash(h),
		KindZSet:   NewZSet(z),
	}

	for kind, e := range entries {
		if e.Kind != kind {
			t.Errorf("constructor for %s produced kind %s", kind, e.Kind)
		}
		_, isStr := e.Str()
		_, isList := e.List()
		_, isHash := e.Hash()
		_, isZSet := e.ZSet()
		got := map[Kind]bool{KindString: isStr, KindList: isList, KindHash: isHash, KindZSet: isZSet}
		for k, ok := range got {
			if ok != (k == kind) {
				t.Errorf("entry of kind %s: accessor for %s returned ok=%v", kind, k, ok)
			}
		}
	}

	if got, _ := entries[KindList].List(); got != l {
		t.Error("List() must return the same pointer that was stored")
	}
	if got, _ := entries[KindHash].Hash(); got != h {
		t.Error("Hash() must return the same pointer that was stored")
	}
	if got, _ := entries[KindZSet].ZSet(); got != z {
		t.Error("ZSet() must return the same pointer that was stored")
	}
}

// TestEntryWrongValueType covers a hand-built entry whose Kind says "list" but
// whose Value is not a *ds.List (the tests in other packages do this on
// purpose). The accessor must say "not a list" instead of panicking.
func TestEntryWrongValueType(t *testing.T) {
	e := Entry{Kind: KindList}
	if _, ok := e.List(); ok {
		t.Fatal("List() on an entry without a *ds.List must report false")
	}
}

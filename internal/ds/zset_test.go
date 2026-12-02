package ds

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"sort"
	"testing"
)

// newTestRand returns a deterministic random generator for tests.
func newTestRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, 99))
}

// ---------- Hash ----------

func TestHash(t *testing.T) {
	h := NewHash()
	if h.Len() != 0 {
		t.Fatal("a new hash must be empty")
	}
	if _, ok := h.Get("missing"); ok {
		t.Fatal("Get on a missing field must report false")
	}

	if !h.Set("name", []byte("nikhil")) {
		t.Error("the first Set of a field must report it as new")
	}
	if h.Set("name", []byte("N")) {
		t.Error("overwriting a field must NOT report it as new")
	}
	if v, ok := h.Get("name"); !ok || string(v) != "N" {
		t.Errorf("Get = %q,%v after overwrite", v, ok)
	}
	h.Set("city", []byte("x"))
	if h.Len() != 2 {
		t.Errorf("Len = %d", h.Len())
	}

	if !h.Delete("city") || h.Delete("city") {
		t.Error("Delete must report true once, then false")
	}
	if h.Len() != 1 {
		t.Errorf("Len after delete = %d", h.Len())
	}
}

func TestHashEach(t *testing.T) {
	h := NewHash()
	for i := 0; i < 10; i++ {
		h.Set(fmt.Sprintf("f%d", i), []byte("v"))
	}
	n := 0
	h.Each(func(string, []byte) bool { n++; return true })
	if n != 10 {
		t.Fatalf("Each visited %d fields, want 10", n)
	}
	n = 0
	h.Each(func(string, []byte) bool { n++; return n < 3 })
	if n != 3 {
		t.Fatalf("Each did not stop early: visited %d", n)
	}
}

// ---------- ZSet ----------

// checkZSet verifies EVERY structural invariant of the sorted set. The skip
// list has many moving parts (lanes, spans, backward pointers, tail), so the
// randomized test below calls this after every single operation.
func checkZSet(t *testing.T, z *ZSet) {
	t.Helper()
	sl := z.sl

	// 1. Walk level 0: collect the order and check it is strictly sorted.
	var order []*skipNode
	for nd := sl.header.level[0].forward; nd != nil; nd = nd.level[0].forward {
		order = append(order, nd)
	}
	if len(order) != sl.length || len(order) != len(z.scores) {
		t.Fatalf("skip list has %d nodes, length field %d, map %d", len(order), sl.length, len(z.scores))
	}
	for i, nd := range order {
		if s, ok := z.scores[nd.member]; !ok || s != nd.score {
			t.Fatalf("node %q: map says %v,%v, node says %v", nd.member, s, ok, nd.score)
		}
		if i > 0 && !before(order[i-1], nd.score, nd.member) {
			t.Fatalf("order violated at %d: (%v,%q) then (%v,%q)",
				i, order[i-1].score, order[i-1].member, nd.score, nd.member)
		}
	}

	// 2. backward pointers and the tail.
	for i, nd := range order {
		var wantBack *skipNode
		if i > 0 {
			wantBack = order[i-1]
		}
		if nd.backward != wantBack {
			t.Fatalf("node %d has a wrong backward pointer", i)
		}
	}
	if len(order) == 0 {
		if sl.tail != nil {
			t.Fatal("an empty list must have a nil tail")
		}
	} else if sl.tail != order[len(order)-1] {
		t.Fatal("tail is not the last node")
	}

	// 3. Spans. On every lane, a forward pointer that points at a node must
	// skip exactly as many level-0 nodes as the distance (in positions) to its
	// target.
	position := map[*skipNode]int{sl.header: 0}
	for i, nd := range order {
		position[nd] = i + 1
	}
	for lane := 0; lane < sl.level; lane++ {
		nd := sl.header
		for {
			next := nd.level[lane].forward
			if next == nil {
				// A pointer to nothing has no meaningful span (Redis does not
				// maintain one either), so there is nothing to check.
				break
			}
			if got, want := nd.level[lane].span, position[next]-position[nd]; got != want {
				t.Fatalf("lane %d: node at position %d has span %d, want %d", lane, position[nd], got, want)
			}
			nd = next
		}
	}
	// Lanes above sl.level must be unused.
	if sl.level > 1 && sl.header.level[sl.level-1].forward == nil {
		t.Fatalf("top lane %d is in use but empty", sl.level-1)
	}
	for lane := sl.level; lane < skipMaxLevel; lane++ {
		if sl.header.level[lane].forward != nil {
			t.Fatalf("lane %d is above sl.level but has nodes", lane)
		}
	}
}

// members extracts the member names of a result, for compact comparisons.
func members(es []ZEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Member
	}
	return out
}

func TestZSetBasics(t *testing.T) {
	z := newZSetSeeded(1)
	if z.Len() != 0 {
		t.Fatal("a new set must be empty")
	}
	if _, ok := z.Score("x"); ok {
		t.Fatal("Score of a missing member must report false")
	}
	if _, ok := z.Rank("x"); ok {
		t.Fatal("Rank of a missing member must report false")
	}
	if z.Remove("x") {
		t.Fatal("Remove of a missing member must report false")
	}

	if !z.Add("b", 2) || !z.Add("a", 1) || !z.Add("c", 3) {
		t.Fatal("adding new members must report true")
	}
	if z.Add("b", 2) {
		t.Error("re-adding with the same score must report false")
	}
	if z.Add("b", 10) {
		t.Error("updating a score must report false (not a new member)")
	}
	checkZSet(t, z)

	if s, _ := z.Score("b"); s != 10 {
		t.Errorf("Score(b) = %v after update", s)
	}
	// Order is now a(1), c(3), b(10).
	if got := members(z.Range(0, 2)); !reflect.DeepEqual(got, []string{"a", "c", "b"}) {
		t.Errorf("order = %v", got)
	}
	for member, want := range map[string]int{"a": 0, "c": 1, "b": 2} {
		if r, ok := z.Rank(member); !ok || r != want {
			t.Errorf("Rank(%s) = %d,%v; want %d", member, r, ok, want)
		}
	}

	if !z.Remove("c") || z.Remove("c") {
		t.Error("Remove must report true once then false")
	}
	checkZSet(t, z)
	if z.Len() != 2 {
		t.Errorf("Len = %d", z.Len())
	}
}

func TestZSetTieBreakByMember(t *testing.T) {
	z := newZSetSeeded(2)
	// Equal scores are ordered by member name, byte-wise.
	for _, m := range []string{"pear", "apple", "fig", "banana"} {
		z.Add(m, 5)
	}
	checkZSet(t, z)
	want := []string{"apple", "banana", "fig", "pear"}
	if got := members(z.Range(0, 3)); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestZSetRangeAndRevRange(t *testing.T) {
	z := newZSetSeeded(3)
	for i, m := range []string{"a", "b", "c", "d", "e"} {
		z.Add(m, float64(i+1))
	}
	if got := members(z.Range(1, 3)); !reflect.DeepEqual(got, []string{"b", "c", "d"}) {
		t.Errorf("Range(1,3) = %v", got)
	}
	if got := members(z.RevRange(0, 1)); !reflect.DeepEqual(got, []string{"e", "d"}) {
		t.Errorf("RevRange(0,1) = %v", got)
	}
	if got := members(z.RevRange(1, 4)); !reflect.DeepEqual(got, []string{"d", "c", "b", "a"}) {
		t.Errorf("RevRange(1,4) = %v", got)
	}
	// Invalid indexes return nothing instead of panicking.
	for _, bad := range [][2]int{{-1, 2}, {3, 1}, {0, 5}, {5, 6}} {
		if z.Range(bad[0], bad[1]) != nil || z.RevRange(bad[0], bad[1]) != nil {
			t.Errorf("range %v must return nil", bad)
		}
	}
	if NewZSet().Range(0, 0) != nil {
		t.Error("Range on an empty set must return nil")
	}
}

func TestZSetRangeByScore(t *testing.T) {
	z := newZSetSeeded(4)
	for i, m := range []string{"a", "b", "c", "d", "e"} {
		z.Add(m, float64(i+1)) // scores 1..5
	}
	incl := func(v float64) ScoreBound { return ScoreBound{Value: v} }
	excl := func(v float64) ScoreBound { return ScoreBound{Value: v, Exclusive: true} }
	inf := math.Inf(1)

	tests := []struct {
		name     string
		min, max ScoreBound
		want     []string
	}{
		{"inclusive", incl(2), incl(4), []string{"b", "c", "d"}},
		{"exclusive min", excl(2), incl(4), []string{"c", "d"}},
		{"exclusive max", incl(2), excl(4), []string{"b", "c"}},
		{"both exclusive", excl(2), excl(4), []string{"c"}},
		{"everything", incl(-inf), incl(inf), []string{"a", "b", "c", "d", "e"}},
		{"between scores", incl(2.5), incl(3.5), []string{"c"}},
		{"nothing in range", incl(10), incl(20), nil},
		{"min above max", incl(4), incl(2), nil},
		{"single point", incl(3), incl(3), []string{"c"}},
		{"single point exclusive", excl(3), incl(3), nil},
	}
	for _, tc := range tests {
		got := members(z.RangeByScore(tc.min, tc.max))
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestZSetInfinitiesAndNegatives(t *testing.T) {
	z := newZSetSeeded(5)
	z.Add("low", math.Inf(-1))
	z.Add("neg", -5.5)
	z.Add("zero", 0)
	z.Add("high", math.Inf(1))
	checkZSet(t, z)
	if got := members(z.Range(0, 3)); !reflect.DeepEqual(got, []string{"low", "neg", "zero", "high"}) {
		t.Fatalf("order = %v", got)
	}
}

func TestZSetEach(t *testing.T) {
	z := newZSetSeeded(6)
	z.Add("b", 2)
	z.Add("a", 1)
	var seen []string
	z.Each(func(m string, s float64) bool {
		seen = append(seen, fmt.Sprintf("%s=%v", m, s))
		return true
	})
	if !reflect.DeepEqual(seen, []string{"a=1", "b=2"}) {
		t.Fatalf("Each = %v", seen)
	}
	n := 0
	z.Each(func(string, float64) bool { n++; return false })
	if n != 1 {
		t.Fatalf("Each did not stop early: %d", n)
	}
}

// TestZSetAgainstModel is the big one. It performs thousands of random Add,
// update and Remove operations on the skip list based ZSet and on a trivially
// correct model (a map that is SORTED on demand), checking after every step
// that: the structure is internally consistent, ranges and ranks match the
// model, and score ranges match.
//
// Several seeds run, and the seed is printed on failure so the exact sequence
// can be replayed.
func TestZSetAgainstModel(t *testing.T) {
	for seed := uint64(1); seed <= 5; seed++ {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			z := newZSetSeeded(seed)
			model := map[string]float64{}
			rng := newTestRand(seed + 100)

			for step := 0; step < 1500; step++ {
				member := fmt.Sprintf("m%02d", rng.IntN(40))
				switch rng.IntN(4) {
				case 0, 1: // add or update; few distinct scores force ties
					score := float64(rng.IntN(15))
					_, existed := model[member]
					if added := z.Add(member, score); added == existed {
						t.Fatalf("step %d: Add(%s) added=%v but existed=%v", step, member, added, existed)
					}
					model[member] = score
				case 2:
					_, existed := model[member]
					if removed := z.Remove(member); removed != existed {
						t.Fatalf("step %d: Remove(%s) = %v, existed %v", step, member, removed, existed)
					}
					delete(model, member)
				case 3: // random remove of the lowest, to churn the head
					if sorted := sortedModel(model); len(sorted) > 0 && rng.IntN(5) == 0 {
						z.Remove(sorted[0].Member)
						delete(model, sorted[0].Member)
					}
				}

				checkZSet(t, z)
				compareWithModel(t, z, model, step)
			}
		})
	}
}

// sortedModel returns the model's entries in (score, member) order.
func sortedModel(model map[string]float64) []ZEntry {
	out := make([]ZEntry, 0, len(model))
	for m, s := range model {
		out = append(out, ZEntry{m, s})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score < out[j].Score
		}
		return out[i].Member < out[j].Member
	})
	return out
}

// compareWithModel checks ranks, ranges and score ranges against the model.
func compareWithModel(t *testing.T, z *ZSet, model map[string]float64, step int) {
	t.Helper()
	sorted := sortedModel(model)
	if z.Len() != len(sorted) {
		t.Fatalf("step %d: Len %d, model %d", step, z.Len(), len(sorted))
	}
	if len(sorted) == 0 {
		return
	}

	// The full ascending order, and the full descending order.
	if got := z.Range(0, len(sorted)-1); !reflect.DeepEqual(got, sorted) {
		t.Fatalf("step %d: Range = %v, model %v", step, got, sorted)
	}
	rev := make([]ZEntry, len(sorted))
	for i, e := range sorted {
		rev[len(sorted)-1-i] = e
	}
	if got := z.RevRange(0, len(sorted)-1); !reflect.DeepEqual(got, rev) {
		t.Fatalf("step %d: RevRange = %v, model %v", step, got, rev)
	}

	// Every member's rank and score.
	for i, e := range sorted {
		if r, ok := z.Rank(e.Member); !ok || r != i {
			t.Fatalf("step %d: Rank(%s) = %d,%v; want %d", step, e.Member, r, ok, i)
		}
		if s, ok := z.Score(e.Member); !ok || s != e.Score {
			t.Fatalf("step %d: Score(%s) = %v,%v", step, e.Member, s, ok)
		}
	}

	// A sub-range from the middle (exercises byRank spans).
	if len(sorted) >= 4 {
		from, to := 1, len(sorted)-2
		if got := z.Range(from, to); !reflect.DeepEqual(got, sorted[from:to+1]) {
			t.Fatalf("step %d: Range(%d,%d) = %v", step, from, to, got)
		}
	}

	// A score range, inclusive and exclusive, against a filter of the model.
	lo, hi := 3.0, 9.0
	for _, exclusive := range []bool{false, true} {
		var want []ZEntry
		for _, e := range sorted {
			okLo := e.Score > lo || (!exclusive && e.Score == lo)
			okHi := e.Score < hi || (!exclusive && e.Score == hi)
			if okLo && okHi {
				want = append(want, e)
			}
		}
		got := z.RangeByScore(ScoreBound{lo, exclusive}, ScoreBound{hi, exclusive})
		if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Fatalf("step %d: RangeByScore(exclusive=%v) = %v, want %v", step, exclusive, got, want)
		}
	}
}

// TestZSetLarge builds a bigger set in ascending, descending and random insert
// order to make sure the lanes stay consistent when there are many levels.
func TestZSetLarge(t *testing.T) {
	const n = 3000
	orders := map[string]func(i int) int{
		"ascending":  func(i int) int { return i },
		"descending": func(i int) int { return n - 1 - i },
		"shuffled":   func(i int) int { return (i * 7919) % n }, // 7919 is prime, so this visits every value
	}
	for name, order := range orders {
		t.Run(name, func(t *testing.T) {
			z := newZSetSeeded(7)
			for i := 0; i < n; i++ {
				v := order(i)
				z.Add(fmt.Sprintf("m%05d", v), float64(v))
			}
			checkZSet(t, z)
			if z.Len() != n {
				t.Fatalf("Len = %d", z.Len())
			}
			if r, _ := z.Rank("m01500"); r != 1500 {
				t.Errorf("Rank = %d, want 1500", r)
			}
			// Remove every other member and re-verify.
			for v := 0; v < n; v += 2 {
				z.Remove(fmt.Sprintf("m%05d", v))
			}
			checkZSet(t, z)
			if r, _ := z.Rank("m01501"); r != 750 {
				t.Errorf("Rank after removals = %d, want 750", r)
			}
		})
	}
}

func TestZSetNewIsUsable(t *testing.T) {
	// NewZSet seeds itself randomly; it must work like the seeded one.
	z := NewZSet()
	z.Add("x", 1)
	if r, ok := z.Rank("x"); !ok || r != 0 {
		t.Fatalf("Rank = %d,%v", r, ok)
	}
}

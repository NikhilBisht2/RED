package ds

import "math/rand/v2"

// ZEntry is one member of a sorted set together with its score.
type ZEntry struct {
	Member string
	Score  float64
}

// ScoreBound is one end of a score range for RangeByScore. Redis writes an
// exclusive bound as "(5": the value 5 itself is NOT part of the range.
type ScoreBound struct {
	Value     float64
	Exclusive bool
}

// ZSet is a sorted set: unique members, each with a floating point score,
// ordered by (score, member). It is the value behind ZADD, ZRANGE, ZRANK ...
//
// It combines TWO structures, each good at what the other is bad at:
//
//	scores  map member -> score   "what is this member's score?" in O(1),
//	                              and "is this member present?"
//	sl      skip list             "give me the members in order", "what rank is
//	                              this member?", "the 10th to 20th members",
//	                              all in O(log n)
//
// The price is that every change must update BOTH, and they must always agree:
// every member in scores appears exactly once in the skip list with the same
// score, and vice versa. Add and Remove below are the only places that change
// them, which keeps that promise in one spot.
//
// Scores must not be NaN (NaN == NaN is false, which would break the ordering
// and make members impossible to find). The command layer rejects NaN before it
// gets here.
type ZSet struct {
	scores map[string]float64
	sl     *skipList
}

// NewZSet returns an empty sorted set. Its skip list heights are random, so two
// sets holding the same data may have different internal shapes; that never
// changes any result.
func NewZSet() *ZSet {
	return newZSetSeeded(rand.Uint64())
}

// newZSetSeeded is NewZSet with a fixed random seed, so tests can reproduce a
// failure exactly.
func newZSetSeeded(seed uint64) *ZSet {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	return &ZSet{scores: make(map[string]float64), sl: newSkipList(rng)}
}

// Len returns the number of members. O(1).
func (z *ZSet) Len() int { return len(z.scores) }

// Score returns the score of member. ok is false if it is not in the set.
func (z *ZSet) Score(member string) (score float64, ok bool) {
	score, ok = z.scores[member]
	return score, ok
}

// Add inserts member with score, or updates its score if it is already there.
// It returns true only when the member is NEW (ZADD counts new members).
func (z *ZSet) Add(member string, score float64) (added bool) {
	old, exists := z.scores[member]
	if exists {
		if old == score {
			return false // nothing to do
		}
		// A score change moves the node, so remove it and insert it again.
		z.sl.remove(old, member)
	}
	z.sl.insert(score, member)
	z.scores[member] = score
	return !exists
}

// Remove deletes member and reports whether it was present.
func (z *ZSet) Remove(member string) bool {
	score, exists := z.scores[member]
	if !exists {
		return false
	}
	z.sl.remove(score, member)
	delete(z.scores, member)
	return true
}

// Rank returns the 0-based position of member in ascending order (the lowest
// score has rank 0). ok is false if the member is absent.
func (z *ZSet) Rank(member string) (rank int, ok bool) {
	score, exists := z.scores[member]
	if !exists {
		return 0, false
	}
	return z.sl.rankOf(score, member) - 1, true
}

// Range returns the members at positions from..to INCLUSIVE in ascending order.
// from and to must be valid indexes (use NormalizeRange first); anything else
// returns nil.
func (z *ZSet) Range(from, to int) []ZEntry {
	if from < 0 || from > to || to >= z.Len() {
		return nil
	}
	out := make([]ZEntry, 0, to-from+1)
	nd := z.sl.byRank(from + 1) // byRank is 1-based
	for i := from; i <= to && nd != nil; i++ {
		out = append(out, ZEntry{nd.member, nd.score})
		nd = nd.level[0].forward
	}
	return out
}

// RevRange is Range for DESCENDING order: position 0 is the member with the
// HIGHEST score. from and to must be valid indexes.
func (z *ZSet) RevRange(from, to int) []ZEntry {
	if from < 0 || from > to || to >= z.Len() {
		return nil
	}
	out := make([]ZEntry, 0, to-from+1)
	// Position `from` from the top is rank n-from from the bottom (1-based).
	nd := z.sl.byRank(z.Len() - from)
	for i := from; i <= to && nd != nil; i++ {
		out = append(out, ZEntry{nd.member, nd.score})
		nd = nd.backward
	}
	return out
}

// RangeByScore returns the members whose score lies between min and max, in
// ascending order. Either bound may be exclusive. A range with min above max
// returns nothing.
func (z *ZSet) RangeByScore(min, max ScoreBound) []ZEntry {
	var out []ZEntry
	for nd := z.sl.firstAtOrAbove(min.Value, min.Exclusive); nd != nil; nd = nd.level[0].forward {
		if nd.score > max.Value || (max.Exclusive && nd.score == max.Value) {
			break // scores only grow from here on
		}
		out = append(out, ZEntry{nd.member, nd.score})
	}
	return out
}

// Each calls fn for every member in ascending order until fn returns false.
// fn must not change the set. Used by the AOF rewrite.
func (z *ZSet) Each(fn func(member string, score float64) bool) {
	for nd := z.sl.header.level[0].forward; nd != nil; nd = nd.level[0].forward {
		if !fn(nd.member, nd.score) {
			return
		}
	}
}

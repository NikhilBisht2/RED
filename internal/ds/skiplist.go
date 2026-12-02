package ds

import "math/rand/v2"

// A SKIP LIST is a sorted linked list with "express lanes".
//
// Picture a sorted linked list. Finding an element means walking it one node at
// a time: O(n). Now give some nodes an extra pointer that jumps 2 nodes ahead,
// a few nodes a pointer that jumps ~4 ahead, fewer still ~8 ahead, and so on:
//
//	level 3:  H ───────────────────────────► 40 ────────────► nil
//	level 2:  H ──────────► 20 ───────────► 40 ────────────► nil
//	level 1:  H ────► 10 ─► 20 ────► 30 ──► 40 ──► 50 ─────► nil
//	level 0:  H ─► 5 ─► 10 ─► 20 ─► 25 ─► 30 ─► 40 ─► 50 ─► nil
//
// A search starts on the top lane, runs forward while the next node is still
// smaller than the target, then drops one lane down and repeats. It touches
// about log(n) nodes, like a balanced tree, but the code is far simpler: no
// rotations. Balance comes from chance: a new node gets a random height (each
// extra level with probability 1/4), so on average the lanes thin out
// geometrically.
//
// Redis uses a skip list for sorted sets, and this one follows the same design,
// including SPANS: every forward pointer remembers how many level-0 nodes it
// jumps over. Adding spans up while searching gives the RANK (position) of a
// node, and walking by spans finds the node at a given rank, both in
// O(log n). That is what makes ZRANK and ZRANGE start..stop fast.
//
// Order: by score ascending, and by member (byte-wise) when scores are equal.
// Every (score, member) pair is unique because the ZSet never stores a member
// twice.

const (
	// skipMaxLevel caps the height. With p = 1/4, 32 levels comfortably cover
	// 4^32 elements, far more than fits in memory.
	skipMaxLevel = 32
	// skipP is the chance that a node also appears on the next level up.
	skipP = 0.25
)

// skipLevel is one forward pointer of a node, plus how many level-0 steps it
// skips (its "span").
type skipLevel struct {
	forward *skipNode
	span    int
}

// skipNode is one element. level[i] is its pointer on lane i, so a node of
// height 3 has level[0], level[1] and level[2].
type skipNode struct {
	member   string
	score    float64
	backward *skipNode // previous node on level 0, used for reverse walks and the tail
	level    []skipLevel
}

// skipList is the ordered structure itself.
type skipList struct {
	header *skipNode // a dummy node of full height that starts every lane
	tail   *skipNode // last node, nil when empty
	length int       // number of real nodes
	level  int       // number of lanes currently in use (1..skipMaxLevel)
	rng    *rand.Rand
}

// newSkipList creates an empty list that draws its random heights from rng.
// Tests pass a seeded generator so failures are reproducible.
func newSkipList(rng *rand.Rand) *skipList {
	return &skipList{
		header: &skipNode{level: make([]skipLevel, skipMaxLevel)},
		level:  1,
		rng:    rng,
	}
}

// randomLevel returns a height: 1 with probability 3/4, 2 with 3/16, and so on.
func (sl *skipList) randomLevel() int {
	lvl := 1
	for lvl < skipMaxLevel && sl.rng.Float64() < skipP {
		lvl++
	}
	return lvl
}

// before reports whether node x sorts strictly before the pair (score, member).
func before(x *skipNode, score float64, member string) bool {
	return x.score < score || (x.score == score && x.member < member)
}

// insert adds a new (score, member). The caller (ZSet) guarantees the member is
// not already present.
//
// Two arrays record the search path, one entry per lane:
//
//	update[i]  the LAST node on lane i that is before the new one; its forward
//	           pointer is the one that must be redirected to the new node
//	rank[i]    how many level-0 nodes lie between the header and update[i]
//
// rank is what lets us fix the spans afterwards.
func (sl *skipList) insert(score float64, member string) {
	var update [skipMaxLevel]*skipNode
	var rank [skipMaxLevel]int

	x := sl.header
	for i := sl.level - 1; i >= 0; i-- {
		// The rank at the start of lane i is the rank where lane i+1 stopped.
		if i == sl.level-1 {
			rank[i] = 0
		} else {
			rank[i] = rank[i+1]
		}
		for x.level[i].forward != nil && before(x.level[i].forward, score, member) {
			rank[i] += x.level[i].span
			x = x.level[i].forward
		}
		update[i] = x
	}

	// Pick a height. If it is taller than any node so far, the new lanes start
	// at the header and, being empty, "jump" over the whole list.
	lvl := sl.randomLevel()
	if lvl > sl.level {
		for i := sl.level; i < lvl; i++ {
			rank[i] = 0
			update[i] = sl.header
			update[i].level[i].span = sl.length
		}
		sl.level = lvl
	}

	// Splice the new node into every lane it belongs to.
	x = &skipNode{member: member, score: score, level: make([]skipLevel, lvl)}
	for i := 0; i < lvl; i++ {
		x.level[i].forward = update[i].level[i].forward
		update[i].level[i].forward = x

		// rank[0]-rank[i] is how many level-0 nodes sit between update[i] and
		// the insertion point. The old jump is split into two shorter jumps.
		x.level[i].span = update[i].level[i].span - (rank[0] - rank[i])
		update[i].level[i].span = (rank[0] - rank[i]) + 1
	}
	// Lanes above the new node's height now jump over one more node.
	for i := lvl; i < sl.level; i++ {
		update[i].level[i].span++
	}

	// Maintain the backward pointer and the tail.
	if update[0] != sl.header {
		x.backward = update[0]
	}
	if x.level[0].forward != nil {
		x.level[0].forward.backward = x
	} else {
		sl.tail = x
	}
	sl.length++
}

// remove deletes the node with exactly this (score, member). It reports whether
// such a node existed.
func (sl *skipList) remove(score float64, member string) bool {
	var update [skipMaxLevel]*skipNode

	x := sl.header
	for i := sl.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && before(x.level[i].forward, score, member) {
			x = x.level[i].forward
		}
		update[i] = x
	}

	x = x.level[0].forward
	if x == nil || x.score != score || x.member != member {
		return false
	}

	// Unlink x from every lane. On lanes where x is not present, the pointer
	// that jumps over it now jumps over one node fewer.
	for i := 0; i < sl.level; i++ {
		if update[i].level[i].forward == x {
			update[i].level[i].span += x.level[i].span - 1
			update[i].level[i].forward = x.level[i].forward
		} else {
			update[i].level[i].span--
		}
	}
	if x.level[0].forward != nil {
		x.level[0].forward.backward = x.backward
	} else {
		sl.tail = x.backward
	}
	// Lanes that became empty are no longer in use.
	for sl.level > 1 && sl.header.level[sl.level-1].forward == nil {
		sl.level--
	}
	sl.length--
	return true
}

// rankOf returns the 1-based position of (score, member), or 0 if absent.
func (sl *skipList) rankOf(score float64, member string) int {
	rank := 0
	x := sl.header
	for i := sl.level - 1; i >= 0; i-- {
		// Advance while the next node is before OR EQUAL to the target.
		for x.level[i].forward != nil {
			next := x.level[i].forward
			if before(next, score, member) || (next.score == score && next.member == member) {
				rank += x.level[i].span
				x = next
			} else {
				break
			}
		}
		if x != sl.header && x.score == score && x.member == member {
			return rank
		}
	}
	return 0
}

// byRank returns the node at 1-based position rank, or nil if out of range.
// It walks lanes by spans: keep jumping while the jump does not overshoot.
func (sl *skipList) byRank(rank int) *skipNode {
	if rank < 1 || rank > sl.length {
		return nil
	}
	traversed := 0
	x := sl.header
	for i := sl.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && traversed+x.level[i].span <= rank {
			traversed += x.level[i].span
			x = x.level[i].forward
		}
		if traversed == rank {
			return x
		}
	}
	return nil
}

// firstAtOrAbove returns the first node whose score is >= min (or > min when
// exclusive), or nil if there is none. ZRANGEBYSCORE starts from there and
// then just walks level 0.
func (sl *skipList) firstAtOrAbove(min float64, exclusive bool) *skipNode {
	x := sl.header
	for i := sl.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil {
			s := x.level[i].forward.score
			if s < min || (exclusive && s == min) {
				x = x.level[i].forward
			} else {
				break
			}
		}
	}
	return x.level[0].forward
}

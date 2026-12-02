package store

// Match reports whether s matches the glob pattern, with the same syntax as
// the Redis KEYS command:
//
//   - any sequence of bytes, including none
//     ?        exactly one byte
//     [abc]    one byte out of a, b or c
//     [a-z]    one byte in the range a..z   (a reversed range like [z-a] also works)
//     [^abc]   one byte NOT in the set
//     \x       the literal byte x (use it to match a literal * ? [ or \)
//
// Like Redis, matching works on BYTES, not Unicode characters: keys are
// binary-safe, and this needs no allocation (the previous rune-based version
// allocated two slices per key, i.e. 2 million allocations for KEYS on 1M keys).
// The only visible effect is that ? matches one byte, so it matches half of a
// multi-byte UTF-8 character. Redis behaves the same.
//
// HOW IT WORKS (linear-time "star backtracking", not recursion)
//
// We walk the pattern (p) and the string (i) together:
//
//   - a normal element that matches advances both;
//   - on '*' we remember "the star was here, and it has so far swallowed
//     nothing" (starP, starS) and carry on, trying to match the REST of the
//     pattern against the REST of the string;
//   - on a mismatch we go back to the last star, let it swallow one more byte
//     (starS++), and retry the rest of the pattern from there.
//
// Only the LAST star ever needs remembering: if the part after it fails, an
// earlier star could never fix that, because the last star can already
// absorb anything. This gives O(len(pattern) * len(s)) in the worst case.
// The naive recursive approach is exponential on input like "a*a*a*a*b"
// against "aaaaaaaaaaaaaaaa".
func Match(pattern, s string) bool {
	p, i := 0, 0 // current position in pattern and in s
	starP := -1  // pattern position just AFTER the last '*' seen (-1 = none yet)
	starS := 0   // position in s where that star's current attempt started

	for i < len(s) {
		// Case 1: a star. Collapse "**" into one and remember where we are.
		if p < len(pattern) && pattern[p] == '*' {
			for p < len(pattern) && pattern[p] == '*' {
				p++
			}
			starP, starS = p, i // star swallows zero bytes for now
			continue
		}

		// Case 2: an ordinary element that matches the current byte.
		if p < len(pattern) {
			if next, ok := matchOne(pattern, p, s[i]); ok {
				p, i = next, i+1
				continue
			}
		}

		// Case 3: mismatch (or pattern exhausted while s has bytes left).
		// If there was a star, make it swallow one more byte and retry.
		if starP >= 0 {
			starS++
			i = starS
			p = starP
			continue
		}

		return false // mismatch and no star to fall back on
	}

	// s is fully consumed. The pattern may still have trailing stars, which
	// can match the empty string. Anything else left over means no match.
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// matchOne tests the single pattern element that starts at pattern[p] (never
// a '*', Match handles those) against the byte c. If it matches, next is the
// pattern position after that element; next is meaningless when ok is false.
func matchOne(pattern string, p int, c byte) (next int, ok bool) {
	switch pattern[p] {
	case '?':
		return p + 1, true

	case '\\':
		if p+1 < len(pattern) {
			// "\x": the byte after the backslash is taken literally.
			// (Fixes a bug in the old code: a failed escape used to fall
			// through and let an escaped '*' act as a wildcard.)
			return p + 2, pattern[p+1] == c
		}
		return p + 1, c == '\\' // a lone trailing backslash is a literal backslash

	case '[':
		if matched, after, closed := matchClass(pattern, p, c); closed {
			return after, matched
		}
		return p + 1, c == '[' // no closing ']': treat '[' as an ordinary character

	default:
		// Note: '*' can never reach here. The old code had no case for it, so a
		// '*' in the pattern was compared as a literal when the string also had
		// a '*' at that spot, which broke patterns like "*b" against "*xb".
		return p + 1, pattern[p] == c
	}
}

// matchClass evaluates a bracket expression such as [abc], [a-z] or [^a-c0-9]
// starting at pattern[start] == '['.
//
// matched : whether c is accepted by the class (negation already applied)
// next    : pattern position right after the closing ']'
// closed  : false if there is no closing ']' (the caller then treats '[' literally)
//
// It parses and evaluates in ONE pass (the old version scanned for ']' first
// and then walked the class a second time).
func matchClass(pattern string, start int, c byte) (matched bool, next int, closed bool) {
	i := start + 1

	negate := false
	if i < len(pattern) && pattern[i] == '^' {
		negate = true
		i++
	}

	found := false
	for i < len(pattern) {
		if pattern[i] == ']' {
			return found != negate, i + 1, true // XOR: negation flips the result
		}

		lo := pattern[i]
		if lo == '\\' && i+1 < len(pattern) { // escaped member, e.g. [\]]
			i++
			lo = pattern[i]
		}

		// A range "lo-hi": '-' followed by something that is not the closing
		// ']' (so "[a-]" means 'a' and '-', not a broken range).
		if i+2 < len(pattern) && pattern[i+1] == '-' && pattern[i+2] != ']' {
			hi := pattern[i+2]
			i += 2
			if hi == '\\' && i+1 < len(pattern) { // escaped range end
				i++
				hi = pattern[i]
			}
			if lo > hi { // [z-a] is accepted as [a-z], same as Redis
				lo, hi = hi, lo
			}
			if c >= lo && c <= hi {
				found = true
			}
		} else if c == lo {
			found = true
		}
		i++
	}

	return false, 0, false // reached the end of the pattern without a ']'
}

package store

import (
	"math"
	"time"
)

// importSeqBase is where an imported row's sequence starts: the UPPER half of
// the per-millisecond space. The live allocator counts from 0, so an imported
// id can equal a live one only in a millisecond where this node minted more
// than 512 rows of one table — and even then copyTable notices and refuses
// rather than dropping the row (see verifyIgnored).
const importSeqBase = seqPerMs / 2

// importIDs derives the ids a copy into a SHARED store gives its rows. Each id
// is a function of the ROW — the time it was written, this node's bits and its
// position among the rows of its millisecond — never of when the copy runs.
// Two properties follow, and the import's safety rests on both:
//
//   - A copy is REPEATABLE. Running it again (an upload interrupted half way
//     and the replica then lost, an operator re-running `hap migrate`) produces
//     the same ids, so INSERT OR IGNORE recognizes every row already there.
//     Ids minted from the clock would duplicate each one instead.
//
//   - An old row stays OLD. Every "newest by id" query and every decision floor
//     compares ids across the fleet, so a year-old kill event or decision given
//     an id from today would become the current kill state, and would count as
//     fresh evidence for a rule an operator has since reset.
//
// Rows arrive in ascending old-id order and leave in ascending new-id order
// whatever their timestamps say; importTimes settles what time each counts as.
type importIDs struct {
	node int64
	last map[string]importPos
}

// importPos is the last position handed out for one table.
type importPos struct{ ms, seq int64 }

func newImportIDs(node uint16) *importIDs {
	return &importIDs{node: int64(node & 0xFFF), last: map[string]importPos{}}
}

// next returns the id for the next row of table, atMs being its importTimes.
func (g *importIDs) next(table string, atMs int64) int64 {
	p, seen := g.last[table]
	ms := max(atMs-idEpochMs, 0)
	switch {
	case !seen || ms > p.ms:
		p = importPos{ms: ms, seq: importSeqBase}
	case p.seq+1 < seqPerMs:
		p.seq++
	default:
		p = importPos{ms: p.ms + 1, seq: importSeqBase}
	}
	g.last[table] = p
	return p.ms<<22 | g.node<<10 | p.seq
}

// importTimes returns the time each row counts as written at, from the rows'
// own timestamps in old-id order: never later than any row that FOLLOWS it. A
// clock that ran ahead for a while and was put right leaves rows stamped later
// than their successors; taken at its word one of those would push everything
// after it forward in time.
//
// The other rows are what a wrong timestamp is judged by, not today's date: a
// repeat of the copy next week must give the same answer. Only a row with
// nothing after it can still be ahead of now, and it counts as its
// predecessor's time, as does one with no usable timestamp.
func importTimes(stamps []int64, now time.Time) []int64 {
	out := make([]int64, len(stamps))
	low := int64(math.MaxInt64)
	for i := len(stamps) - 1; i >= 0; i-- {
		if stamps[i] >= idEpochMs && stamps[i] <= now.UnixMilli() {
			low = min(low, stamps[i])
		}
		out[i] = low
	}
	last := int64(0)
	for i, ms := range out {
		if ms == math.MaxInt64 {
			out[i] = last
		}
		last = out[i]
	}
	return out
}

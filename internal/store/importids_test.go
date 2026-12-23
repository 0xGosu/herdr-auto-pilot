package store

import (
	"slices"
	"testing"
	"time"
)

// TestImportIDsKeepARowsPlaceInTime pins what the import relies on: ids are a
// function of the rows alone, ascend in copy order whatever the timestamps say,
// and sort among live ids by when the row was WRITTEN.
func TestImportIDsKeepARowsPlaceInTime(t *testing.T) {
	now := time.UnixMilli(idEpochMs).Add(400 * 24 * time.Hour)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	live := func(d time.Duration) int64 {
		return NewTimeOrderedIDs(7, func() time.Time { return now.Add(d) }).MustNext()
	}
	stamps := []int64{0, at(-3 * time.Hour), at(-2 * time.Hour), at(-2 * time.Hour), at(-150 * time.Minute),
		at(48 * time.Hour), at(-time.Hour), at(-50 * time.Minute)}
	run := func(now time.Time) []int64 {
		g := newImportIDs(7)
		var out []int64
		for _, ms := range importTimes(stamps, now) {
			out = append(out, g.next("t", ms))
		}
		return out
	}
	ids := run(now)
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Errorf("row %d: id %d does not follow %d", i, ids[i], ids[i-1])
		}
	}
	// The second repeat is past the future row's own time.
	for _, d := range []time.Duration{24 * time.Hour, 72 * time.Hour} {
		if later := run(now.Add(d)); !slices.Equal(later, ids) {
			t.Errorf("the same rows imported %s later got other ids", d)
		}
	}
	if last := ids[6]; last <= live(-90*time.Minute) || last >= live(-55*time.Minute) {
		t.Errorf("a row an hour old got id %d, outside its hour", last)
	}
	// The row stamped two days ahead stays with its neighbours: at its word it
	// would outrank everything this node writes until then.
	if ids[5] >= live(0) {
		t.Errorf("a row stamped in the future got id %d, above a live one", ids[5])
	}
	for _, id := range ids {
		if id>>10&0xFFF != 7 {
			t.Errorf("id %d carries node bits %d", id, id>>10&0xFFF)
		}
	}
	if g := newImportIDs(7); g.next("a", at(-time.Hour)) != g.next("b", at(-time.Hour)) {
		t.Error("one table's rows shift another's ids")
	}
}

// TestImportIDsSurviveABurst: more rows in one millisecond than the import's
// half of the sequence space holds.
func TestImportIDsSurviveABurst(t *testing.T) {
	now := time.UnixMilli(idEpochMs + 1_000_000)
	g := newImportIDs(1)
	seen := map[int64]bool{}
	prev := int64(-1)
	for range 3 * seqPerMs {
		id := g.next("t", now.UnixMilli()-1000)
		if seen[id] || id <= prev {
			t.Fatalf("id %d repeats or goes back after %d", id, prev)
		}
		seen[id], prev = true, id
	}
}

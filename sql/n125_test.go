package sql

// N-125: a RANGE offset frame's head and tail only move forward, as
// Postgres's update_frameheadpos / update_frametailpos move theirs.
// Each row's edge is the running maximum of the exact edges the offset
// defines, which differ only when key ± offset does not grow with the
// key: a month offset that clamps the day at a month end, on a key with
// a time of day. The expected values below are PostgreSQL 17.11's.

import (
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/interval"
)

// exactRangeEdge is the per-row edge search rangeEdges replaced, kept as
// the oracle: a binary search for the edge key(n) ± off defines, with no
// memory of the previous row's.
func (fr *framer) exactRangeEdge(n int, off any, preceding, end bool) int {
	v := fr.keys[n]
	if v == nil {
		g := fr.groupOf[n]
		if end {
			return fr.groups[g].hi
		}
		return fr.groups[g].lo
	}
	sub, less := preceding, end
	if fr.desc {
		sub, less = !sub, !less
	}
	rt := newRangeTest(v, off, sub, less)
	return fr.nnLo + sort.Search(fr.nnHi-fr.nnLo, func(i int) bool {
		return rt.in(fr.keys[fr.nnLo+i]) != end
	})
}

// TestN125RangeEdgesRunningMax checks rangeEdges against the running
// maximum of the exact edges over random sorted partitions: integer
// keys with ties, month-end timestamps under month offsets, both sort
// orders, NULLs at either end, and every pair of offset bounds. It also
// counts the rows whose exact edge moved back, so the timestamp case is
// known to have exercised the rule.
func TestN125RangeEdgesRunningMax(t *testing.T) {
	r := rand.New(rand.NewSource(125))
	mon, err := interval.Parse("1 mon")
	if err != nil {
		t.Fatal(err)
	}
	monDay, err := interval.Parse("1 mon 1 day")
	if err != nil {
		t.Fatal(err)
	}
	// Month ends with a time of day: the clamp sends 03-30 00:00 back
	// to 02-29 00:00, before 03-29 22:00's 02-29 22:00.
	monthEndTS := func() any {
		y := 2023 + r.Intn(2)
		m := time.Month(1 + r.Intn(12))
		day := 26 + r.Intn(6) // 26..31; time.Date normalizes past the month end
		return time.Date(y, m, day, r.Intn(4)*6, 0, 0, 0, time.UTC).UnixMicro()
	}
	intKey := func() any { return int64(r.Intn(40)) }

	type keyKind struct {
		name    string
		gen     func() any
		offs    []any
		keyType bytdb.ColType
	}
	kinds := []keyKind{
		{"int", intKey, []any{int64(0), int64(3), int64(10)}, bytdb.TInt},
		{"timestamp", monthEndTS, []any{mon, monDay}, bytdb.TTimestampNTZ},
	}
	offsetBounds := []FrameBoundType{BoundOffsetPreceding, BoundOffsetFollowing}
	backSteps := map[string]int{}
	for _, kind := range kinds {
		for trial := range 300 {
			size := 1 + r.Intn(40)
			desc := r.Intn(2) == 0
			nullsFirst := r.Intn(2) == 0
			nulls := r.Intn(4)
			// Sort the non-NULL keys in the window's direction and put
			// the NULLs at the end NULLS FIRST/LAST names, which is the
			// order sortPartition hands the framer.
			var vals []any
			for range size - nulls {
				vals = append(vals, kind.gen())
			}
			slices.SortFunc(vals, func(a, b any) int {
				c, _ := compareVals(a, b)
				if desc {
					return -c
				}
				return c
			})
			for range nulls {
				if nullsFirst {
					vals = slices.Insert(vals, 0, any(nil))
				} else {
					vals = append(vals, nil)
				}
			}
			keys := make([][]any, len(vals))
			for i, v := range vals {
				keys[i] = []any{v}
			}
			off := kind.offs[r.Intn(len(kind.offs))]
			for _, sb := range offsetBounds {
				for _, eb := range offsetBounds {
					fs := frameSpec{mode: FrameRange, start: sb, end: eb,
						startNum: off, endNum: off, keyType: kind.keyType}
					wx := &winExec{fs: fs, w: &ExWindow{OrderBy: []OrderItem{{Desc: desc}}}}
					groups, groupOf := wx.peerGroups(keys, len(keys))
					fr := wx.newFramer(keys, groups, groupOf)
					for _, side := range []struct {
						got       []int
						preceding bool
						end       bool
					}{
						{fr.heads, sb == BoundOffsetPreceding, false},
						{fr.tails, eb == BoundOffsetPreceding, true},
					} {
						runMax := 0
						for n := range len(keys) {
							exact := fr.exactRangeEdge(n, off, side.preceding, side.end)
							if exact < runMax {
								backSteps[kind.name]++
							}
							runMax = max(runMax, exact)
							if side.got[n] != runMax {
								t.Fatalf("%s trial %d (desc=%v nulls first=%v off=%v start=%v end=%v, end side=%v): row %d edge %d, want running max %d (exact %d)\nkeys %v",
									kind.name, trial, desc, nullsFirst, off, sb, eb, side.end, n, side.got[n], runMax, exact, vals)
							}
						}
					}
				}
			}
		}
	}
	// Integer keys never step back; month-end timestamps must have.
	if backSteps["int"] != 0 {
		t.Errorf("integer keys stepped back %d times", backSteps["int"])
	}
	if backSteps["timestamp"] == 0 {
		t.Error("no timestamp partition stepped back: the month clamp went untested")
	}
}

// TestN125MonthRangeFramesMatchPostgres pins PostgreSQL 17.11's results
// for month offsets at month ends, from both edges and both offset
// directions. b = 2^(id-1), so each sum names its frame's rows.
func TestN125MonthRangeFramesMatchPostgres(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table m (id int primary key, ts timestamp, b int)`)
	exec(t, d, `insert into m values
		(1, '2024-01-30 22:00', 1), (2, '2024-01-31 00:00', 2),
		(3, '2024-02-28 12:00', 4), (4, '2024-02-29 00:00', 8), (5, '2024-02-29 06:00', 16),
		(6, '2024-02-29 22:00', 32), (7, '2024-02-29 23:00', 64),
		(8, '2024-03-29 22:00', 128), (9, '2024-03-30 00:00', 256), (10, '2024-03-31 12:00', 512)`)
	// col renders one int column of an ordered result, NULL as "-".
	col := func(q string) string {
		t.Helper()
		var out []string
		for _, row := range exec(t, d, q).Rows {
			if row[1] == nil {
				out = append(out, "-")
			} else {
				out = append(out, fmt.Sprint(row[1]))
			}
		}
		return fmt.Sprint(out)
	}
	for _, c := range []struct{ frame, want string }{
		// id 9: 03-30 00:00 - 1 mon = 02-29 00:00 reaches back to id 4,
		// but the head stays at id 6, where id 8's 02-29 22:00 put it.
		{"order by ts range between '1 mon' preceding and current row",
			"[1 3 7 15 31 63 127 224 480 992]"},
		// The tail keeps id 8's (after id 6) for ids 9 and 10.
		{"order by ts range between unbounded preceding and '1 mon' preceding",
			"[- - - - - - - 63 63 63]"},
		{"order by ts range between '1 mon' preceding and '1 mon' preceding",
			"[- - - - - - - 32 32 32]"},
		// FOLLOWING: 01-30 22:00 + 1 mon = 02-29 22:00, then 01-31
		// 00:00 + 1 mon = 02-29 00:00 for the next row.
		{"order by ts range between current row and '1 mon' following",
			"[63 62 124 120 112 224 192 896 768 512]"},
		{"order by ts range between '1 mon' following and unbounded following",
			"[992 992 896 896 896 896 768 - - -]"},
		// DESC: id 1's head stays at id 4, where id 2 put it.
		{"order by ts desc range between '1 mon' preceding and current row",
			"[15 14 124 120 112 224 192 896 768 512]"},
		{"order by ts range between '1 mon' preceding and current row exclude current row",
			"[- 1 3 7 15 31 63 96 224 480]"},
	} {
		q := fmt.Sprintf("select id, sum(b) over (%s) from m order by id", c.frame)
		if got := col(q); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", q, got, c.want)
		}
		// The recompute strategy reads the same bounds.
		np43Same(t, d, q)
	}
	// The value functions read the same frames: id 2's tail keeps id
	// 1's (after id 6, not after id 4), id 9's head keeps id 8's (id 6,
	// not id 4).
	wantRows(t, d, `select id, first_value(id) over w, last_value(id) over w, nth_value(id, 2) over w from m
		window w as (order by ts range between '1 mon' preceding and '1 mon' following) order by id`,
		[][]any{
			{int64(1), int64(1), int64(6), int64(2)}, {int64(2), int64(1), int64(6), int64(2)},
			{int64(3), int64(1), int64(7), int64(2)}, {int64(4), int64(1), int64(7), int64(2)},
			{int64(5), int64(1), int64(7), int64(2)}, {int64(6), int64(1), int64(8), int64(2)},
			{int64(7), int64(1), int64(8), int64(2)}, {int64(8), int64(6), int64(10), int64(7)},
			{int64(9), int64(6), int64(10), int64(7)}, {int64(10), int64(6), int64(10), int64(7)},
		})
}

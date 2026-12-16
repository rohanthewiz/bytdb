package sql

// topn.go: bounded top-N collection for ORDER BY ... LIMIT without an
// index that serves the order (deep-look D-43).
//
// The executor used to collect every matching row, stable-sort them all
// and keep OFFSET+LIMIT: 60 ms for ORDER BY x LIMIT 10 over 100k rows
// against 27 ms for the scan alone, and every row counted against the
// result row cap, so a large table refused the query with 54000 though
// it returns ten rows. A max-heap of the best OFFSET+LIMIT rows seen so
// far holds the answer instead:
//
//	row arrives ─► heap not full? ── yes ─► push
//	                   │ no
//	                   ▼
//	         better than the heap's worst? ── yes ─► replace the worst, sift
//	                   │ no
//	                   ▼
//	                discard
//
// Ties must break exactly as the stable sort broke them — by arrival —
// so each entry carries its arrival number and the ordering compares it
// last. A newcomer that ties the worst on every key therefore loses, as
// it would have sorted after it.

import (
	"container/heap"
	"slices"
)

type topEntry struct {
	row []any
	seq int64 // arrival order: the stable sort's tie-break
}

// topN keeps the n best rows under keys.
type topN struct {
	keys []sortKey
	n    int64
	h    topHeap
	next int64

	// ext is the caller's scratch for building a lent row to offer: the
	// joined row extended by the select list's expressions (execSelect,
	// NP-39). It lives here rather than in the caller's closure because
	// a variable a closure captures and assigns gets a heap allocation
	// of its own — one every SELECT paid, top-N or not — while a top-N
	// is the only collector that is ever offered a lent row.
	ext []any
}

// topHeap is a max-heap: the root is the worst row kept.
type topHeap struct {
	keys    []sortKey
	entries []topEntry
}

func newTopN(keys []sortKey, n int64) *topN {
	return &topN{keys: keys, n: n, h: topHeap{keys: keys}}
}

// order compares two entries as the stable sort orders rows: by the sort
// keys in turn, then by arrival.
func (h *topHeap) order(a, b topEntry) int {
	for _, k := range h.keys {
		c := keyCmp(a.row[k.ord], b.row[k.ord], k.desc, k.nulls)
		if c != 0 {
			return c
		}
	}
	switch {
	case a.seq < b.seq:
		return -1
	case a.seq > b.seq:
		return 1
	}
	return 0
}

func (h *topHeap) Len() int           { return len(h.entries) }
func (h *topHeap) Less(i, j int) bool { return h.order(h.entries[i], h.entries[j]) > 0 }
func (h *topHeap) Swap(i, j int)      { h.entries[i], h.entries[j] = h.entries[j], h.entries[i] }
func (h *topHeap) Push(x any)         { h.entries = append(h.entries, x.(topEntry)) }
func (h *topHeap) Pop() any {
	last := h.entries[len(h.entries)-1]
	h.entries = h.entries[:len(h.entries)-1]
	return last
}

// add offers one row, which the collector then owns: it is held as is
// if kept, and its slice may later be overwritten (see put). It reports
// whether the heap grew (see put).
func (t *topN) add(row []any) bool { return t.put(row, false) }

// offer is add for a row the caller only lends (NP-39): a scan's reused
// slice, or a scratch row built over one. It is copied only if it is
// kept. Most rows of a large input are not — each must beat the worst
// of the best n seen so far, and after the first n rows of a random
// order only about n·ln(N/n) of N ever do — so the rows that lose cost
// no slice at all.
func (t *topN) offer(row []any) bool { return t.put(row, true) }

// put is add and offer: lent says whether row must be copied to be
// kept.
//
// The row a newcomer displaces is dropped for good, and every held row
// is the collector's own (added, or copied when offered), so its slice
// is recycled for the newcomer's copy when it has room: past the first
// n rows a lent input then costs no allocation even when it wins.
//
// grew reports whether the row count went up, which only the first n
// rows can do: a replacement holds as many rows as before, and a loser
// or a zero-size collector holds none more. The caller charges its row
// budget only then (NP-47). Charging every offer re-checked an
// unchanged count, and rowBudget.check polls the memory ceiling when
// the count is a multiple of memCheckEvery — so a full heap of 1,024
// rows, or an empty one under LIMIT 0, polled CheckMemory on every row
// the scan produced.
func (t *topN) put(row []any, lent bool) (grew bool) {
	if t.n <= 0 {
		return false
	}
	e := topEntry{row: row, seq: t.next}
	t.next++
	if int64(len(t.h.entries)) < t.n {
		if lent {
			e.row = slices.Clone(row)
		}
		heap.Push(&t.h, e)
		return true
	}
	if t.h.order(e, t.h.entries[0]) < 0 {
		if lent {
			// append into the displaced row's slice: it reallocates only
			// when that slice is too short for this row.
			e.row = append(t.h.entries[0].row[:0], row...)
		}
		t.h.entries[0] = e
		heap.Fix(&t.h, 0)
	}
	return false
}

// held is how many rows the collector holds (what the row budget sees).
func (t *topN) held() int { return len(t.h.entries) }

// sorted returns the kept rows in final order.
func (t *topN) sorted() [][]any {
	slices.SortFunc(t.h.entries, t.h.order)
	rows := make([][]any, len(t.h.entries))
	for i, e := range t.h.entries {
		rows[i] = e.row
	}
	return rows
}

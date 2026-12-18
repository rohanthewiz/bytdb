package bytdb

import (
	"iter"
	"slices"
	"strings"

	"github.com/rohanthewiz/serr"
)

// An any-order index scan (Txn.ScanAnyOrder, N-153) yields the rows
// of an index range in whatever order is cheapest to fetch them.
//
// An ordered index scan fetches each entry's row with a lookup from the
// primary tree's root: about 135 ns when the pks arrive in key order (an
// equality on one value: entries are ordered by pk within it), and
// several times that when the index order scatters them across the table
// (a range over a column uncorrelated with the key), since each lookup
// then misses the cache from the root down. Over a range that holds most
// of a table, the lookups make an index scan 3-7x slower than a full scan
// of the same table.
//
// A consumer that does not care about order (a count, an aggregate) can
// have the rows in primary-key order instead, and in that order they can
// be read with one walk of the primary tree, as Postgres's bitmap heap
// scan reads the heap in page order:
//
//	index range   (a=0,pk 7) (a=0,pk 2) (a=0,pk 9) (a=0,pk 4) ...   <- Ascend over the index
//	                   \          \          \          \
//	batch (sorted)      2  4  7  9 ...                               <- up to anyOrderBatchRows pks
//	                    |  |  |  |
//	primary tree   1 [2] 3 [4] 5 6 [7] 8 [9] ...                      <- one Ascend from pk 2,
//	                                                                     skipping 1 3 5 6 8
//
// The walk pays for the rows it passes that are not in the batch. When
// the batch is dense in the span it covers, the walk is much cheaper than
// a lookup per pk. When it is sparse (a selective range, or a small
// batch spread over a large table) it is not, so the walk gives up once
// it has skipped walkSkipRatio rows per row it matched (plus some slack),
// and the rest of the batch is fetched by lookups, in pk order. A sparse
// batch then costs a little more than the ordered scan did: the same
// lookups, plus building the batch, a second pass over it and the walk's
// attempt, about 14 ns an entry. Measured on 100k rows
// (BenchmarkN153AnyOrder, M1 Pro, a scan reading one column; the ordered
// scan first): an equality holding 99% of the rows, 26.6 ms -> 10.9 ms;
// 50%, 14.3 -> 7.2; 10%, 3.8 -> 2.9; a range holding 99% with its pks
// scattered, 53 -> 27; 10% of them, 5.1 -> 3.8; 1%, 4% slower (329 ->
// 343 us for an equality, 356 -> 369 us for a scattered range). Telling
// a sparse span apart before batching it would take the primary tree's
// rank of a key (btype's IndexOf), which btypedb does not offer.
//
// What this does not do: make a non-selective index scan as cheap as a
// full scan (7.9 ms in the same measurement). Without statistics the
// planner cannot know a range is non-selective, and the walk is what
// keeps the index path within reach of a full scan when it is.
//
// The scan reads the same range, records the same reads (serializable
// mode) and yields each row exactly once, as the ordered scan does. It
// still fetches the first anyOrderLead entries one by one, in index
// order: a short range (an IN-list probe, the inner side of a nested
// loop, a correlated subquery per outer row) never builds a batch, so it
// costs what it did, and a batch is only built for a range long enough to
// amortize it.
var (
	// anyOrderLead is how many entries an any-order scan fetches one by
	// one, in index order, before it batches the rest. A batch costs a
	// copy of its pks, a sort unless they arrive sorted, and the walk's
	// setup (an Ascend: a lookup and a few allocations), which a range of
	// a handful of rows would not win back.
	anyOrderLead = 64
	// anyOrderBatchRows and anyOrderBatchBytes cap a batch, by entries
	// and by pk bytes. The walk only pays when a batch is dense in the
	// part of the table it spans, and a range whose pks are scattered
	// across the table is dense in it only once a batch holds a good
	// share of the range: on 100k rows, batches of 1k-4k scattered pks
	// gained nothing, 16k gained 30%, 64k gained 55%. 64k entries of an
	// integer pk (9 bytes) hold about 2 MB at once, counting the sorted
	// string copy; the byte cap bounds a wide pk's batch to about twice
	// that cap. Variables so tests can shrink them.
	anyOrderBatchRows  = 1 << 16
	anyOrderBatchBytes = 4 << 20
)

const (
	// walkMin is the smallest batch the walk is tried for. Below it the
	// walk's setup is a large share of the batch, and lookups do as well.
	walkMin = 8
	// walkSkipRatio and walkSkipSlack bound the rows the walk may pass
	// without matching: it gives up once it has skipped more than
	// walkSkipRatio*matched + walkSkipSlack of them. A walk step (one
	// row passed: a key compared, no decode) costs about a twentieth of
	// a lookup that misses the cache, so a ratio of 16 keeps the walk
	// only where it is clearly cheaper, and bounds a walk that turns out
	// sparse to about the cost of the lookups it replaced. The slack
	// lets the walk get past an initial gap before the ratio applies.
	walkSkipRatio = 16
	walkSkipSlack = 64
	// probeSample and probeGaps size walkPays's probe of an unsorted
	// batch: a sample of about probeSample pks, walked across probeGaps
	// of its gaps. More gaps judge a batch of uneven density better, and
	// cost a dense batch a longer probe it reads again.
	probeSample = 32
	probeGaps   = 2
)

// scanIndexRowsAnyOrder is scanIndexRows for a consumer that takes the
// rows in any order: the same range, rows and reads, with a long range's
// rows fetched in primary-key batches. need and buf are scanRows's. See
// the file comment.
func scanIndexRowsAnyOrder(v kvView, desc *TableDesc, idx *IndexDesc, from, to []any, toIncl bool, need []bool, buf []any) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		start, end, err := indexScanRange(desc, idx, from, to, toIncl)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// The same claim as the ordered scan's: the entries' range.
		// The rows fetched through them are marked one by one, by
		// rowFromIndexEntry in the lead and by the batch otherwise.
		markReadRange(v, start, end)
		s := anyOrderScan{
			v: v, desc: desc, idx: idx, need: need, buf: buf,
			rowPrefix: string(appendIndexPrefix(nil, desc.ID, primaryIndexID)),
		}
		n := 0
		for k, val := range v.Ascend(start) {
			if k >= end {
				break
			}
			if n < anyOrderLead {
				// The lead: fetched one by one, in index order, exactly
				// as scanIndexRows does.
				n++
				row, err := rowFromIndexEntry(v, desc, idx, k, val, need, buf, &s.rk)
				if !yield(row, err) || err != nil {
					return
				}
				continue
			}
			if err := s.add(k, val); err != nil {
				yield(Row{}, err)
				return
			}
			// A full batch is fetched from inside the index walk. Both
			// walks read the same transaction view without writing it,
			// as the ordered scan's lookups already do from inside it.
			if s.full() && !s.flush(yield) {
				return
			}
		}
		s.flush(yield)
	}
}

// anyOrderScan holds one any-order scan's batch and buffers.
type anyOrderScan struct {
	v    kvView
	desc *TableDesc
	idx  *IndexDesc
	need []bool
	buf  []any
	// rowPrefix is the primary index's key prefix for desc: a row key is
	// rowPrefix followed by its pk bytes, which are the bytes the index
	// entries carry (see rowFromIndexEntry).
	rowPrefix string
	// rk is the row-key buffer, reused for every lookup and decode (see
	// rowFromIndexEntry on why it is one heap buffer).
	rk []byte
	// pks is the batch: each entry's pk as a string, so the batch sorts
	// with the plain string comparison and compares with the primary
	// tree's string keys. Reused from batch to batch.
	//
	// A pk-suffixed entry's pk is the tail of its key, and the key is
	// the tree's own string, which never changes: the batch holds that
	// tail, a substring, with no copy. A unique-form entry's pk is its
	// value, a []byte, which the batch copies into arena; flush makes
	// one string of arena and points those entries' pks into it (vals
	// says where). Copying every pk instead cost a sparse range 8%: the
	// growing copies were most of what the batch allocated.
	pks   []string
	arena []byte
	vals  []valPK
	// sample is walkPays's sample of an unsorted batch, reused.
	sample []string
}

// valPK places a unique-form entry's pk, copied into the batch's arena
// at [lo, hi), at pks[i].
type valPK struct{ i, lo, hi int }

// add validates one index entry and appends its pk to the batch.
func (s *anyOrderScan) add(key string, val []byte) error {
	// The stack copy is rowFromIndexEntry's: indexEntryPK needs bytes,
	// and []byte(key) would allocate for nearly every entry. Only the
	// pk's length and source are kept from it.
	var entryBuf [2 * keyBufCap]byte
	pk, inVal, err := indexEntryPK(s.desc, s.idx, append(entryBuf[:0], key...), val)
	if err != nil {
		return err
	}
	s.pks = growDoubling(s.pks, 1)
	if !inVal {
		// The pk ends the key (indexEntryPK checked nothing follows it).
		s.pks = append(s.pks, key[len(key)-len(pk):])
		return nil
	}
	lo := len(s.arena)
	s.arena = append(growDoubling(s.arena, len(pk)), pk...)
	s.vals = append(growDoubling(s.vals, 1), valPK{i: len(s.pks), lo: lo, hi: len(s.arena)})
	s.pks = append(s.pks, "") // set by flush
	return nil
}

// growDoubling returns s with room for n more elements, doubling its
// capacity when it has to grow. append grows a slice of more than 256
// elements by about a quarter at a time, so a batch built by append
// alone is copied about five times over on its way to its cap: 5.4 MB
// of string headers for a scan of 90k entries whose batch is 1 MiB.
// Doubling copies it about twice. The batch's slices are reused across
// its flushes, so a long range grows them once.
func growDoubling[E any](s []E, n int) []E {
	if len(s)+n <= cap(s) {
		return s
	}
	ns := make([]E, len(s), max(2*cap(s), len(s)+n, 64))
	copy(ns, s)
	return ns
}

// full reports whether the batch has reached either cap.
func (s *anyOrderScan) full() bool {
	return len(s.pks) >= anyOrderBatchRows || len(s.arena) >= anyOrderBatchBytes
}

// flush fetches and yields the batch's rows, in pk order unless the
// batch is sparse and unsorted (see walkPays), then empties the batch.
// It reports false when the scan must stop: yield asked to, or a row
// failed.
func (s *anyOrderScan) flush(yield func(Row, error) bool) bool {
	if len(s.pks) == 0 {
		return true
	}
	// The unique-form pks: one string copy of the arena, sliced. (A
	// string made from the bytes rather than over them, so that reusing
	// the arena for the next batch cannot change a pk.)
	if len(s.vals) > 0 {
		all := string(s.arena)
		for _, v := range s.vals {
			s.pks[v.i] = all[v.lo:v.hi]
		}
		s.arena, s.vals = s.arena[:0], s.vals[:0]
	}
	pks := s.pks
	// The next batch starts empty. pks stays valid until it is
	// appended to, after this batch is done.
	s.pks = s.pks[:0]
	// An equality's entries are in pk order already (an index orders
	// ties by pk), so the check usually saves the sort. A batch that
	// is not sorted is sorted only if the walk could pay for it: a
	// sparse batch's walk gives up within a few dozen rows, and its
	// lookups then gain nothing from pk order, so its sort (a tenth of
	// a 1%-of-the-table range's whole cost, measured) would be wasted.
	walk := len(pks) >= walkMin
	if !slices.IsSorted(pks) {
		if walk = walk && s.walkPays(pks); walk {
			slices.Sort(pks)
		}
	}
	i := 0
	if walk {
		var more bool
		if i, more = s.walk(pks, yield); !more {
			return false
		}
	}
	// Whatever the walk left (all of it, for a small or sparse batch):
	// one lookup per pk, in pk order, or in the entries' order when the
	// batch was left unsorted.
	for ; i < len(pks); i++ {
		s.rk = append(append(s.rk[:0], s.rowPrefix...), pks[i]...)
		rv, ok := getMarked(s.v, s.rk)
		if !ok {
			yield(Row{}, serr.New("index entry points at a missing row", "table", s.desc.Name, "index", s.idx.Name))
			return false
		}
		row, err := decodeRowPKInto(s.desc, s.rk[len(s.rowPrefix):], rv, s.need, s.buf)
		if !yield(row, err) || err != nil {
			return false
		}
	}
	return true
}

// walkPays reports whether a walk over the batch, once sorted, is
// likely to pay for the sort: whether the batch is dense in the span of
// the primary tree it covers. It is asked only of a batch that arrived
// unsorted (an index range whose pks scatter), so that a sparse one,
// whose walk would give up, is not sorted for nothing.
//
// It judges from a sample: every step-th pk, about probeSample of them,
// sorted (cheap at that size). Between two neighbouring sample pks the
// batch holds about step pks, so a walk over the batch would skip about
// a step-th as many rows per pk as a walk over the sample skips per
// sample pk. The probe walks from the sample's first pk across
// probeGaps of its gaps, with the batch walk's budget scaled up by step:
//
//	sample      s0 ........ s1 ........ s2          rows walked: ~2*step/density
//	batch       s0 . . . .  s1 . . . .  s2          step pks per gap
//	pays iff    reaching s_j within j*walkSkipRatio*step + walkSkipSlack
//	            rows, for j = 1..probeGaps
//
// That walks a few percent of the batch's span when it is dense, which
// the batch's own walk then reads again, and at most about as many rows
// as the batch holds when it is sparse: far less than sorting it. A
// batch too small to sample is sorted, and its walk decides.
func (s *anyOrderScan) walkPays(pks []string) bool {
	step := len(pks) / probeSample
	if step < 2 {
		return true
	}
	sample := s.sample[:0]
	for i := 0; i < len(pks); i += step {
		sample = append(sample, pks[i])
	}
	slices.Sort(sample)
	s.sample = sample
	// The budget grows by a gap's worth per sample pk reached, as the
	// walk's own does per pk matched, so a sparse batch is given up
	// inside the first gap rather than after probeGaps of them.
	gapBudget := walkSkipRatio * step
	s.rk = append(append(s.rk[:0], s.rowPrefix...), sample[0]...)
	j, walked := 1, 0
	for k := range s.v.Ascend(string(s.rk)) {
		if !strings.HasPrefix(k, s.rowPrefix) {
			// Past the table's rows before reaching a sample pk: that
			// pk has no row. Lookups find and report it.
			return false
		}
		// Reaching (or passing: a pk with no row, or a duplicate) the
		// next sample pks. probeGaps gaps crossed within budget: dense.
		for j < len(sample) && k[len(s.rowPrefix):] >= sample[j] {
			if j++; j > probeGaps {
				return true
			}
		}
		if j == len(sample) {
			return true // a sample shorter than the gaps, all reached
		}
		if walked++; walked > gapBudget*j+walkSkipSlack {
			return false
		}
	}
	return false // the store ended: as past the table
}

// walk yields the rows of sorted pks from one walk of the primary tree,
// starting at the first. It returns how many pks it yielded (a prefix of
// pks) and false if the scan must stop.
//
// It stops early, leaving the rest to flush's lookups, when the walk
// stops paying (see walkSkipRatio), and also when it finds a pk with no
// row: the walk reaches a key past it, or the end of the table. The
// lookup for that pk then fails with the ordered scan's error, so a
// dangling entry is reported the same way on either path.
func (s *anyOrderScan) walk(pks []string, yield func(Row, error) bool) (int, bool) {
	s.rk = append(append(s.rk[:0], s.rowPrefix...), pks[0]...)
	i, matched, skipped := 0, 0, 0
	for k, val := range s.v.Ascend(string(s.rk)) {
		if !strings.HasPrefix(k, s.rowPrefix) {
			return i, true // past the table's rows: pks[i] has none
		}
		switch c := strings.Compare(k[len(s.rowPrefix):], pks[i]); {
		case c < 0:
			// A row that is not in the batch.
			if skipped++; skipped > walkSkipRatio*matched+walkSkipSlack {
				return i, true
			}
			continue
		case c > 0:
			return i, true // passed pks[i]: it has no row
		}
		// The row of pks[i]. k is the tree's own string, so marking it
		// (serializable mode; see rowFromIndexEntry) costs no copy.
		markRead(s.v, k)
		s.rk = append(s.rk[:0], pks[i]...)
		row, err := decodeRowPKInto(s.desc, s.rk, val, s.need, s.buf)
		if !yield(row, err) || err != nil {
			return i, false
		}
		matched++
		if i++; i == len(pks) {
			return i, true
		}
	}
	return i, true // the store ended: pks[i] has no row
}

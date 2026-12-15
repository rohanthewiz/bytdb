package sql

// NP-45 benchmarks: expression and built-in function hot paths. They
// read np45BenchDB, built once (below), except the two that read the
// deep-look dataset's orders/cust join (sharedBenchDB).
//
//	ExprArith100k        sum(a * 2 + b): two column references per row
//	ExprWhere100k        WHERE a + 1 > b: an expression Cond per row
//	ExprCase100k         count(CASE WHEN a % 2 = 0 THEN s END)
//	ExprJoinQualified    sum(o.amount + c.region) over the orders/cust
//	                     index join: qualified references across two tables
//	AtTimeZone10k        ts AT TIME ZONE 'America/New_York' per row
//	AtTimeZoneOffset10k  ts AT TIME ZONE '+05:30' per row
//	LikePrefix100k       s LIKE 'note number 12%'
//	LikeContains100k     s LIKE '%ber 12%'
//	LikeSuffix100k       s LIKE '%99'
//	LikeUnderscore100k   s LIKE 'note _umber 12%' (the regex path, for contrast)
//	ILikeContains100k    s ILIKE '%NUMBER 12%'
//	RegexMatch100k       s ~ 'ber 12'
//	RegexpReplace10k     regexp_replace(s, '[0-9]+', 'N')
//	RegexpSubstrN10k     regexp_substr(s, '[0-9]', 1, 2): the second match
//	JsonbArrowText100k   doc->>'name'
//	JsonbArrowChain100k  doc->'nested'->>'x'
//	JsonbPathText100k    doc#>>'{nested,x}'
//	JsonbTypeofLarge     jsonb_typeof over 2k documents of ~10 KB
//	JsonbContains100k    doc @> '{"tags":["b"]}'
//	JsonbKeyExists100k   doc ? 'nested'
//	Length100k           sum(length(s))
//	ToChar10k            to_char(ts, 'YYYY-MM-DD HH24:MI:SS')
//	Translate100k        translate(s, 'aeiou', 'AEIOU')
//	CitextReplace10k     replace(ci, 'NOTE', 'n') over a citext column
//	CitextSplitPart10k   split_part(ci, ' ', 2) over a citext column
//	LexStrings           the lexer over a 1,000-row INSERT of text values

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

var (
	np45Once sync.Once
	np45DB   *DB
	np45Err  error
	np45Dir  string
)

// np45BenchDB builds the dataset for the expression benchmarks:
//
//	ex   100,000 rows  id int pk, a int, b float, s text, ts timestamp,
//	                   doc jsonb (~90 bytes), ci citext
//	jd     2,000 rows  id int pk, doc jsonb (~10 KB: 200 members)
func np45BenchDB(b *testing.B) *DB {
	np45Once.Do(func() {
		dir, err := os.MkdirTemp("", "bytdb-np45bench-")
		if err != nil {
			np45Err = err
			return
		}
		np45Dir = dir
		e, err := bytdb.Open(filepath.Join(dir, "np45.db"), bytdb.WithSyncNever())
		if err != nil {
			np45Err = err
			return
		}
		d := New(e)
		for _, q := range []string{
			`CREATE TABLE ex (id int primary key, a int, b float, s text, ts timestamp, doc jsonb, ci citext)`,
			`CREATE TABLE jd (id int primary key, doc jsonb)`,
		} {
			if _, err := d.Exec(q); err != nil {
				np45Err = err
				return
			}
		}
		// A ~10 KB object: 200 members of ~50 bytes each.
		var big strings.Builder
		big.WriteByte('{')
		for k := range 200 {
			if k > 0 {
				big.WriteByte(',')
			}
			fmt.Fprintf(&big, `"key%03d":{"v":%d,"s":"some text value here %d"}`, k, k, k)
		}
		big.WriteByte('}')
		bigDoc := big.String()
		loads := []struct {
			table string
			n     int
			row   func(int) string
		}{
			{"ex", 100_000, func(i int) string {
				return fmt.Sprintf(`(%d, %d, %d.5, 'note number %d', '2024-%02d-%02d %02d:%02d:%02d+00', `+
					`'{"id":%d,"name":"n%d","tags":["a","%c"],"nested":{"x":%d,"y":"z"}}', 'Note Number %d')`,
					i, i%1000, i%777, i, i%12+1, i%28+1, i%24, i%60, i%60, i, i, 'a'+rune(i%3), i, i)
			}},
			{"jd", 2_000, func(i int) string { return fmt.Sprintf(`(%d, '%s')`, i, bigDoc) }},
		}
		for _, l := range loads {
			if np45Err = benchLoad(d, l.table, l.n, l.row); np45Err != nil {
				return
			}
		}
		np45DB = d
	})
	if np45Err != nil {
		b.Fatal(np45Err)
	}
	return np45DB
}

func np45Query(b *testing.B, q string, args ...any) {
	d := np45BenchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := d.Exec(q, args...); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDLExprArith100k(b *testing.B) { np45Query(b, `SELECT sum(a * 2 + b) FROM ex`) }

func BenchmarkDLExprWhere100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE a + 1 > b`)
}

func BenchmarkDLExprCase100k(b *testing.B) {
	np45Query(b, `SELECT count(CASE WHEN a % 2 = 0 THEN s END) FROM ex`)
}

func BenchmarkDLExprJoinQualified(b *testing.B) {
	benchQuery(b, `SELECT sum(o.amount + c.region) FROM orders o JOIN cust c ON c.id = o.cust`)
}

func BenchmarkDLAtTimeZone10k(b *testing.B) {
	np45Query(b, `SELECT count(ts AT TIME ZONE 'America/New_York') FROM ex WHERE id < 10000`)
}

func BenchmarkDLAtTimeZoneOffset10k(b *testing.B) {
	np45Query(b, `SELECT count(ts AT TIME ZONE '+05:30') FROM ex WHERE id < 10000`)
}

func BenchmarkDLLikePrefix100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE s LIKE 'note number 12%'`)
}

func BenchmarkDLLikeContains100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE s LIKE '%ber 12%'`)
}

func BenchmarkDLLikeSuffix100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE s LIKE '%99'`)
}

func BenchmarkDLLikeUnderscore100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE s LIKE 'note _umber 12%'`)
}

func BenchmarkDLILikeContains100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE s ILIKE '%NUMBER 12%'`)
}

func BenchmarkDLRegexMatch100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE s ~ 'ber 12'`)
}

func BenchmarkDLRegexpReplace10k(b *testing.B) {
	np45Query(b, `SELECT count(regexp_replace(s, '[0-9]+', 'N')) FROM ex WHERE id < 10000`)
}

func BenchmarkDLRegexpSubstrN10k(b *testing.B) {
	np45Query(b, `SELECT count(regexp_substr(s, '[0-9]', 1, 2)) FROM ex WHERE id < 10000`)
}

func BenchmarkDLJsonbArrowText100k(b *testing.B) {
	np45Query(b, `SELECT count(doc->>'name') FROM ex`)
}

func BenchmarkDLJsonbArrowChain100k(b *testing.B) {
	np45Query(b, `SELECT count(doc->'nested'->>'x') FROM ex`)
}

func BenchmarkDLJsonbPathText100k(b *testing.B) {
	np45Query(b, `SELECT count(doc#>>'{nested,x}') FROM ex`)
}

func BenchmarkDLJsonbTypeofLarge(b *testing.B) {
	np45Query(b, `SELECT count(jsonb_typeof(doc)) FROM jd`)
}

func BenchmarkDLJsonbContains100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE doc @> '{"tags":["b"]}'`)
}

func BenchmarkDLJsonbKeyExists100k(b *testing.B) {
	np45Query(b, `SELECT count(*) FROM ex WHERE doc ? 'nested'`)
}

func BenchmarkDLLength100k(b *testing.B) { np45Query(b, `SELECT sum(length(s)) FROM ex`) }

func BenchmarkDLToChar10k(b *testing.B) {
	np45Query(b, `SELECT count(to_char(ts, 'YYYY-MM-DD HH24:MI:SS')) FROM ex WHERE id < 10000`)
}

func BenchmarkDLTranslate100k(b *testing.B) {
	np45Query(b, `SELECT count(translate(s, 'aeiou', 'AEIOU')) FROM ex`)
}

func BenchmarkDLCitextReplace10k(b *testing.B) {
	np45Query(b, `SELECT count(replace(ci, 'NOTE', 'n')) FROM ex WHERE id < 10000`)
}

func BenchmarkDLCitextSplitPart10k(b *testing.B) {
	np45Query(b, `SELECT count(split_part(ci, ' ', 2)) FROM ex WHERE id < 10000`)
}

// BenchmarkDLLexStrings lexes a 1,000-row multi-row INSERT of text
// values (~60 KB), the shape of a bulk load: past the parse cache's
// 8 KiB limit, every such statement is lexed afresh.
func BenchmarkDLLexStrings(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("INSERT INTO t VALUES ")
	for i := range 1000 {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "(%d, 'name number %d', 'a somewhat longer description for row %d')", i, i, i)
	}
	src := sb.String()
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := lex(src); err != nil {
			b.Fatal(err)
		}
	}
}

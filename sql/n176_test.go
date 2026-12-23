package sql

// Parenthesised joins (N-176): a LEFT JOIN (b JOIN c ON ...) ON ....
// Also compared with Postgres 17 in sql/difftest/corpus/9zc.

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

// njDB holds four small tables with NULLs, duplicates and gaps in their
// join columns; b.x and c.x are indexed, so steps run as index nested
// loops, hash joins and plain loops alike.
func njDB(t *testing.T) *DB {
	d := openDB(t)
	for _, s := range []string{
		`create table a (id int primary key, x int, y int)`,
		`create table b (id int primary key, x int, y int)`,
		`create table c (id int primary key, x int, z int)`,
		`create table d (id int primary key, x int, w int)`,
		`create index b_x on b (x)`,
		`create index c_x on c (x)`,
		`insert into a values (1,1,1), (2,2,null), (3,3,1), (4,null,2)`,
		`insert into b values (1,1,1), (2,2,2), (3,2,3), (4,9,1)`,
		`insert into c values (1,1,10), (2,2,20), (3,5,30), (4,2,1)`,
		`insert into d values (1,1,5), (2,20,6), (3,3,7)`,
	} {
		exec(t, d, s)
	}
	return d
}

func TestNestedJoinParse(t *testing.T) {
	shape := func(q string) string {
		t.Helper()
		st, err := Parse(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var out []string
		for k, it := range st.(*Select).From {
			lo, hi := joinWindow(st.(*Select).From, k)
			name := it.Table
			if strings.Contains(name, "*") {
				name = "sub"
			}
			out = append(out, fmt.Sprintf("%s:%d-%d", name, lo, hi))
		}
		return strings.Join(out, " ")
	}
	// Each item with the range of items its join is made of.
	for _, c := range []struct{ from, want string }{
		{`a join b on true join c on true`, "a:0-1 b:0-2 c:0-3"},
		{`(a join b on true) join c on true`, "a:0-1 b:0-2 c:0-3"},
		{`((a join b on true))`, "a:0-1 b:0-2"},
		{`a left join (b join c on true) on true`, "a:0-1 b:0-3 c:1-3"},
		{`a left join (b join c on true) on true join d on true`, "a:0-1 b:0-3 c:1-3 d:0-4"},
		{`a join ((b join c on true) join d on true) on true`, "a:0-1 b:0-4 c:1-3 d:1-4"},
		{`a join (b join (c join d on true) on true) on true`, "a:0-1 b:0-4 c:1-4 d:2-4"},
		{`a, (b cross join c)`, "a:0-1 b:0-3 c:1-3"},
		// A comma's right side is as if parenthesised (N-183).
		{`a, b join c on true`, "a:0-1 b:0-3 c:1-3"},
		{`a, b join c on true join d on true`, "a:0-1 b:0-4 c:1-3 d:1-4"},
		{`a join b on true, c join d on true`, "a:0-1 b:0-2 c:0-4 d:2-4"},
		{`a, (b join c on true) join d on true`, "a:0-1 b:0-4 c:1-3 d:1-4"},
		{`a, b, c join d on true`, "a:0-1 b:0-2 c:0-4 d:2-4"},
		// Parentheses that open a query are a derived table's, unless
		// what follows that query says it was only a join's first table.
		{`(select 1) s`, "sub:0-1"},
		{`((select 1) union select 2) s`, "sub:0-1"},
		{`(((select 1)) order by 1) s`, "sub:0-1"},
		{`((select 1) s join b on true)`, "sub:0-1 b:0-2"},
		{`(((select 1) union (select 2)) s join b on true)`, "sub:0-1 b:0-2"},
		{`((values (1)) as s cross join b)`, "sub:0-1 b:0-2"},
	} {
		if got := shape(`select 1 from ` + c.from); got != c.want {
			t.Errorf("%s: %s, want %s", c.from, got, c.want)
		}
	}
	for q, want := range map[string]string{
		`select 1 from (a)`:                                       "syntax error",
		`select 1 from a join (b) on true`:                        "syntax error",
		`select 1 from (a, b)`:                                    "syntax error",
		`select 1 from (a join b on true`:                         "syntax error at end of input",
		`select 1 from ((select 1) s join b on true`:              "syntax error at end of input",
		`select 1 from (a join b on true) as j`:                   "an alias on a parenthesized join is not supported",
		`select 1 from (a join b on true) j`:                      "an alias on a parenthesized join is not supported",
		`select 1 from (a right join b on true)`:                  "only INNER, LEFT",
		`select 1 from ` + strings.Repeat("(", 100_000):           "nested too deeply",
		`select 1 from ` + strings.Repeat("(", 5000) + `a join b`: "nested too deeply",
	} {
		if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.60s: %v, want %s", q, err, want)
		}
	}
}

func TestNestedJoin(t *testing.T) {
	d := njDB(t)
	for _, c := range []struct{ q, want string }{
		// The parentheses decide which rows the LEFT JOIN extends.
		{`select a.id, b.id, c.id from a left join (b join c on b.x = c.x) on a.x = b.x order by 1, 2, 3`,
			"1 1 1 | 2 2 2 | 2 2 4 | 2 3 2 | 2 3 4 | 3 <nil> <nil> | 4 <nil> <nil>"},
		{`select a.id, b.id, c.id from a left join (b left join c on b.id = c.id) on a.x = b.x and c.z > 20 order by 1, 2, 3`,
			"1 <nil> <nil> | 2 3 3 | 3 <nil> <nil> | 4 <nil> <nil>"},
		// A WHERE over the extended side waits for the extension.
		{`select a.id from a left join (b join c on b.x = c.x) on a.x = b.x where c.id is null order by 1`, "3 | 4"},
		// USING inside, outside and across the parentheses.
		{`select x, a.id, b.id, c.id from a left join (b join c using (x)) using (x) where a.id > 1 order by 2, 3, 4`,
			"2 2 2 2 | 2 2 2 4 | 2 2 3 2 | 2 2 3 4 | 3 3 <nil> <nil> | <nil> 4 <nil> <nil>"},
		// An expression condition's bare name is the join's own: a has a
		// y too, but the condition does not see a.
		{`select a.id, b.id, c.id from a left join (b join c on abs(y) = c.id) on a.id = b.id order by 1`,
			"1 1 1 | 2 2 2 | 3 3 3 | 4 4 1"},
		// Lateral items read past the parentheses, as in Postgres.
		{`select a.id, s.v from a left join (b join lateral (select b.x + a.id v) s on true) on a.id = b.id order by 1`,
			"1 2 | 2 4 | 3 5 | 4 13"},
		// In a correlated subquery, whose WHERE and ON read the outer row.
		{`select a.id, (select count(*) from b left join (c join d on c.id = d.id and d.id = a.id) on b.x = c.x) from a order by 1`,
			"1 4 | 2 4 | 3 4 | 4 4"},
		{`select a.id, (select count(c.id) from b left join (c join d on c.id = d.id) on b.x = c.x where c.id = a.id) from a order by 1`,
			"1 1 | 2 2 | 3 0 | 4 0"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
	for q, want := range map[string]string{
		// An inner condition does not see what is outside.
		`select 1 from a left join (b join c on b.id = a.id) on true`:   `invalid reference to FROM-clause entry for table "a"`,
		`select 1 from a left join (b join c on abs(a.id) = 1) on true`: `invalid reference to FROM-clause entry for table "a"`,
		`select x from a left join (b join c using (x)) on a.id = b.id`: `"x" is ambiguous`,
		`select 1 from a join (b join c on b.id = c.id) using (x)`:      `common column name "x" appears more than once in right table`,
		`select 1 from (a join b on true) join c using (x)`:             `common column name "x" appears more than once in left table`,
		`select 1 from a join (b join c using (id)) using (nope)`:       `column "nope" specified in USING clause does not exist in left table`,
		`select 1 from a join (b join a on true) on true`:               "table name appears twice",
	} {
		if _, err := d.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", q, err, want)
		}
	}

	// Through placeholders, a view, and the FROM of UPDATE and DELETE.
	res, err := d.Exec(`select a.id, c.id from a left join (b join c on b.x = c.x and c.z > $1) on a.x = b.x and b.id < $2 order by 1, 2`, 5, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := srfText(res), "1 1 | 2 2 | 3 <nil> | 4 <nil>"; got != want {
		t.Errorf("placeholders: got %s, want %s", got, want)
	}
	exec(t, d, `create view v as select a.id, c.z from a left join (b join c on b.x = c.x) on a.id = b.id`)
	if got, want := srfText(exec(t, d, `select * from v order by 1, 2`)), "1 10 | 2 1 | 2 20 | 3 1 | 3 20 | 4 <nil>"; got != want {
		t.Errorf("view: got %s, want %s", got, want)
	}
	exec(t, d, `update a set y = 100 + c.id from d left join (b join c on b.id = c.id) on b.id = d.id where a.id = d.id`)
	exec(t, d, `delete from a using d left join (b join c on b.x = c.x and c.z > 25) on b.id = d.id where a.id = d.id and c.id is null and a.id < 3`)
	if got, want := srfText(exec(t, d, `select id, y from a order by 1`)), "3 103 | 4 2"; got != want {
		t.Errorf("update and delete: got %s, want %s", got, want)
	}
}

// TestUsingChain: USING over one name joins any number of tables (the
// second one failed: the name was counted once per table already joined,
// not once per merged column).
func TestUsingChain(t *testing.T) {
	d := njDB(t)
	for _, c := range []struct{ q, want string }{
		{`select x, a.id, b.id, c.id from a join b using (x) join c using (x) order by 1, 2, 3, 4`,
			"1 1 1 1 | 2 2 2 2 | 2 2 2 4 | 2 2 3 2 | 2 2 3 4"},
		{`select id, x, d.w from a left join b using (id, x) left join d using (id, x) order by 1`,
			"1 1 5 | 2 2 <nil> | 3 3 7 | 4 <nil> <nil>"},
		// b.x is NULL here, so a chain through it instead of a.x would
		// find no d.
		{`select x, b.id, d.id from a left join b using (x) left join d using (x) where x = 3`, "3 <nil> 3"},
	} {
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

// TestOnExpressionScope: a bare name in an ON expression is looked up
// among the tables joined so far. It was looked up in the whole FROM
// when it ran, so a table joined later made it ambiguous.
func TestOnExpressionScope(t *testing.T) {
	d := njDB(t)
	const q = `select b.id, c.id, a.id from b join c on abs(z) = 10 and abs(y) = 1 join a on a.id = c.id order by 1`
	for range 2 { // the second run reuses the parsed statement
		if got, want := srfText(exec(t, d, q)), "1 1 1 | 4 1 1"; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
}

func TestNestedJoinExplain(t *testing.T) {
	d := njDB(t)
	got := explainText(t, d, `select a.id from a left join (b join c on b.x = c.x) on a.x = b.x and c.z > 5 left join d on d.x = c.z where a.id < 3`)
	want := `Hash Left Join
  Hash Cond: (d.x = c.z)
  ->  Nested Loop Left Join
        ->  Index Scan using a_pkey on a
              Index Cond: (a.id < 3)
        ->  Nested Loop
              ->  Index Scan using b_x on b
                    Index Cond: (b.x = a.x)
              ->  Index Scan using c_x on c
                    Index Cond: (c.x = b.x)
                    Filter: (c.z > 5)
  ->  Seq Scan on d
`
	if got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
}

// TestNestedJoinRandom checks random trees of joins against the same
// trees with every parenthesised join written as a derived table, the
// form that needs no nesting in the executor:
//
//	a LEFT JOIN (b JOIN c ON b.x = c.x) ON a.x = c.id
//	a LEFT JOIN (SELECT b.id AS b_id, ... FROM b JOIN c ON b.x = c.x) s1 ON a.x = s1.c_id
//
// It runs with hash joins and row lending on and off, so every way a
// step can run is covered.
func TestNestedJoinRandom(t *testing.T) {
	d := njDB(t)
	r := rand.New(rand.NewPCG(1, 76))
	cols := map[string][]string{"a": {"id", "x", "y"}, "b": {"id", "x", "y"}, "c": {"id", "x", "z"}, "d": {"id", "x", "w"}}
	nsub := 0

	// A side is one operand in both forms; at maps each of its tables to
	// the derived table its columns are read through ("" for itself).
	type side struct {
		tables    []string
		sql, flat string
		at        map[string]string
	}
	type ref struct{ t, c string }
	pick := func(ts []string) ref {
		t := ts[r.IntN(len(ts))]
		return ref{t, cols[t][r.IntN(3)]}
	}
	// cond writes one conjunct between two sides, in both forms.
	cond := func(l, rt []string, at map[string]string) (string, string) {
		a, b := pick(l), pick(rt)
		var f string
		switch r.IntN(8) {
		case 0:
			f = "%[2]s > " + fmt.Sprint(r.IntN(4))
		case 1:
			f = "%[2]s in (1, 2, 20)"
		case 2:
			f = "abs(%[2]s) = %[1]s"
		case 3:
			f = "(%[1]s = %[2]s or %[2]s is null)"
		default:
			f = "%[1]s = %[2]s"
		}
		flat := func(x ref) string {
			if s := at[x.t]; s != "" {
				return s + "." + x.t + "_" + x.c
			}
			return x.t + "." + x.c
		}
		f = strings.ReplaceAll(f, "%[1]s", "\x01")
		f = strings.ReplaceAll(f, "%[2]s", "\x02")
		put := func(x, y string) string { return strings.NewReplacer("\x01", x, "\x02", y).Replace(f) }
		return put(a.t+"."+a.c, b.t+"."+b.c), put(flat(a), flat(b))
	}
	var tree func(ts []string) side
	tree = func(ts []string) side {
		if len(ts) == 1 {
			return side{tables: ts, sql: ts[0], flat: ts[0], at: map[string]string{ts[0]: ""}}
		}
		i := 1 + r.IntN(len(ts)-1)
		l, rt := tree(ts[:i]), tree(ts[i:])
		if len(rt.tables) > 1 {
			nsub++
			s := fmt.Sprintf("s%d", nsub)
			var list []string
			at := map[string]string{}
			for _, t := range rt.tables {
				for _, c := range cols[t] {
					src := t + "." + c
					if in := rt.at[t]; in != "" {
						src = in + "." + t + "_" + c
					}
					list = append(list, src+" as "+t+"_"+c)
				}
				at[t] = s
			}
			rt.flat = "(select " + strings.Join(list, ", ") + " from " + rt.flat + ") " + s
			rt.sql, rt.at = "("+rt.sql+")", at
		}
		if len(l.tables) > 1 && r.IntN(3) == 0 {
			l.sql = "(" + l.sql + ")"
		}
		out := side{tables: ts, at: map[string]string{}}
		for _, m := range []map[string]string{l.at, rt.at} {
			for k, v := range m {
				out.at[k] = v
			}
		}
		on, onFlat := cond(l.tables, rt.tables, out.at)
		if r.IntN(3) == 0 {
			o, f := cond(l.tables, rt.tables, out.at)
			on, onFlat = on+" and "+o, onFlat+" and "+f
		}
		op := []string{" join ", " left join ", " left join "}[r.IntN(3)]
		out.sql = l.sql + op + rt.sql + " on " + on
		out.flat = l.flat + op + rt.flat + " on " + onFlat
		return out
	}

	defer func() { hashJoins, lendRows = true, true }()
	rows, nested := 0, 0
	for range 600 {
		ts := []string{"a", "b", "c", "d"}
		r.Shuffle(len(ts), func(i, j int) { ts[i], ts[j] = ts[j], ts[i] })
		s := tree(ts[:3+r.IntN(2)])
		var list, flatList, by []string
		for i, t := range s.tables {
			list = append(list, t+".id")
			if in := s.at[t]; in != "" {
				flatList = append(flatList, in+"."+t+"_id")
			} else {
				flatList = append(flatList, t+".id")
			}
			by = append(by, fmt.Sprint(i+1))
		}
		where, whereFlat := "", ""
		if r.IntN(2) == 0 {
			w, f := cond(s.tables[:1], s.tables[1:], s.at)
			where, whereFlat = " where "+w, " where "+f
		}
		order := " order by " + strings.Join(by, ", ")
		q := "select " + strings.Join(list, ", ") + " from " + s.sql + where + order
		ref := "select " + strings.Join(flatList, ", ") + " from " + s.flat + whereFlat + order
		want := exec(t, d, ref).Rows
		rows += len(want)
		if strings.Contains(s.sql, "join (") {
			nested++
		}
		for _, on := range []bool{true, false} {
			for _, lend := range []bool{true, false} {
				hashJoins, lendRows = on, lend
				if got := exec(t, d, q).Rows; !reflect.DeepEqual(got, want) {
					t.Fatalf("hash %v lend %v\n%s\n got %v\n%s\nwant %v", on, lend, q, got, ref, want)
				}
			}
		}
		hashJoins, lendRows = true, true
	}
	if rows < 1000 || nested < 300 {
		t.Errorf("the generator made too little: %d rows, %d nested queries", rows, nested)
	}
}

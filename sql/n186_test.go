package sql

import (
	"strings"
	"testing"
)

// INSERT INTO t AS q (N-186): ON CONFLICT DO UPDATE and RETURNING name the
// target row by the alias. Corpus file 9zg compares the forms with
// Postgres; these add what it cannot see: bytdb's bare names, Describe,
// EXPLAIN, placeholders, and one parsed tree run many times.

func n186DB(t *testing.T) *DB {
	t.Helper()
	d := openDB(t)
	exec(t, d, `create table f (id int primary key, x int, y int)`)
	exec(t, d, `create table excluded (id int primary key, x int, y int)`)
	exec(t, d, `insert into f values (1, 1, 10)`)
	exec(t, d, `insert into excluded values (1, 1, 10)`)
	return d
}

func TestInsertAlias(t *testing.T) {
	d := n186DB(t)
	for _, c := range []struct{ q, want string }{
		{`insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + 1 returning q.y`, "11"},
		{`insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + excluded.y where q.x = 1 returning q.*`, "1 1 16"},
		// A bare name in DO UPDATE is the existing row's (N-185), so it has
		// to take the alias as its qualifier, in SET and in both kinds of
		// WHERE operand.
		{`insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = y + 1 where x = 1 returning y`, "17"},
		{`insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = y + 1 where x + 1 in (2) returning y`, "18"},
		{`insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = y + 1 where x = 2 returning y`, ""},
		{`insert into f as q default values on conflict do nothing returning q.id`, "!"},
		{`insert into f as q values (2, 3, 4) returning q.id + q.y as s, *`, "6 2 3 4"},
		{`insert into f as q (select 3, 3, 3) on conflict do nothing returning q.id`, "3"},
		// An alias tells the two rows apart when the table is called excluded.
		{`insert into excluded as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + excluded.y returning y`, "15"},
		{`insert into public.f as q (id) values (4) returning q.id`, "4"},
	} {
		if c.want == "!" { // no default for the key: fails past the parser
			if got := execErr(t, d, c.q); !strings.Contains(got, `"id"`) {
				t.Errorf("%s: %s", c.q, got)
			}
			continue
		}
		if got := srfText(exec(t, d, c.q)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.q, got, c.want)
		}
	}
}

func TestInsertAliasErrors(t *testing.T) {
	d := n186DB(t)
	const noTable, twice = "no such table in FROM", `table reference "excluded" is ambiguous`
	for _, c := range []struct{ q, want string }{
		// The alias hides the table's own name.
		{`insert into f as q (id) values (1) on conflict (id) do update set y = f.y + 1`, noTable},
		{`insert into f as q (id) values (1) on conflict (id) do update set y = 1 where f.y = 1`, noTable},
		{`insert into f as q (id) values (9) returning f.y`, noTable},
		{`insert into f as q (id) values (9) returning f.*`, noTable},
		// The rows' source does not see the target under either name.
		{`insert into f as q (id, x) values (9, q.id + 1)`, noTable},
		{`insert into f as q select q.id + 9 from f`, noTable},
		// What is wrong with the table is said of the table.
		{`insert into f as q (id) values (1) on conflict (id) do update set nosuch = 1`, `column "nosuch" of relation "f" does not exist`},
		// Both rows answer to excluded. Reading the stored one would turn
		// the usual SET y = excluded.y into no change at all.
		{`insert into f as excluded (id, y) values (1, 5) on conflict (id) do update set y = excluded.y`, twice},
		{`insert into f as excluded (id, y) values (1, 5) on conflict (id) do update set y = 1 where excluded.y = 5`, twice},
		{`insert into f as excluded (id, y) values (1, 5) on conflict (id) do update set y = (select excluded.y)`, twice},
		{`insert into excluded (id, y) values (1, 5) on conflict (id) do update set y = excluded.y`, twice},
		// A bare name is read as the target's (N-185), so as excluded.y.
		{`insert into excluded (id, y) values (1, 5) on conflict (id) do update set y = y + 1`, twice},
	} {
		if got := execErr(t, d, c.q); !strings.Contains(got, c.want) {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
		// Describe scopes the clauses as execution does.
		st, err := d.Prepare(c.q)
		if err != nil {
			t.Errorf("Prepare(%s): %v", c.q, err)
			continue
		}
		if _, err := st.Describe(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Describe(%s): %v, want %s", c.q, err, c.want)
		}
	}
	for _, q := range []string{
		`insert into f q (id) values (9)`, // no AS
		`insert into f q values (9)`,
		`insert into f as (id) values (9)`, // no name
		`insert into f as values (9)`,      // the alias is "values"
	} {
		if got := execErr(t, d, q); !strings.Contains(got, "syntax error") {
			t.Errorf("%s: %s, want a syntax error", q, got)
		}
	}
	if got := srfText(exec(t, d, `select * from f`)); got != "1 1 10" {
		t.Errorf("a refused statement wrote: %s", got)
	}
}

// The extended protocol: placeholders in every clause that names the alias
// get their column's type, the output is described, and the one tree runs
// again and again.
func TestInsertAliasPrepared(t *testing.T) {
	d := n186DB(t)
	st, err := d.Prepare(`insert into f as q (id, y) values ($1, $2)
		on conflict (id) do update set y = q.y + $3 where q.x = $4 returning q.y, q.id as k`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(info.Cols, " "); got != "y k" {
		t.Errorf("columns %q", got)
	}
	if len(info.Params) != 4 {
		t.Fatalf("params %v", info.Params)
	}
	for i, p := range info.Params {
		if p != info.Types[0] { // all int, as q.y is
			t.Errorf("$%d is %v", i+1, p)
		}
	}
	for _, want := range []string{"12 1", "14 1", "16 1"} {
		res, err := st.Exec(int64(1), int64(5), int64(2), int64(1))
		if err != nil {
			t.Fatal(err)
		}
		if got := srfText(res); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestInsertAliasExplain(t *testing.T) {
	d := n186DB(t)
	for _, c := range []struct{ q, want string }{
		{`explain insert into f as q (id) values (1)`, "Insert on f q"},
		{`explain insert into f as f (id) values (1)`, "Insert on f"},
		{`explain insert into f (id) values (1)`, "Insert on f"},
		{`explain update f as q set y = 1`, "Update on f q"}, // the same helper
	} {
		if got := exec(t, d, c.q).Rows[0][0]; got != c.want {
			t.Errorf("%s: %q, want %q", c.q, got, c.want)
		}
	}
}

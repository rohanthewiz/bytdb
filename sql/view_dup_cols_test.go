package sql

import (
	"reflect"
	"testing"
)

// TestCreateViewDuplicateColumns pins N-086: CREATE [OR REPLACE] VIEW
// refuses output columns that repeat a name, with Postgres's 42701
// wording, while a view stored before the check (or through the
// Engine API, which takes text unvalidated) keeps working. PG17 refuses
// every statement in the first list with the same message.
func TestCreateViewDuplicateColumns(t *testing.T) {
	d := openDB(t)
	seedUsers(t, d)

	for _, c := range []struct{ name, q, want string }{
		// Implicit names (N-075) repeat easily.
		{"v1", `create view v1 as select min(age), min(name) from users`, `column "min" specified more than once`},
		// Identical expressions are refused too: the rule is on names.
		{"v2", `create view v2 as select age, age from users`, `column "age" specified more than once`},
		{"v3", `create view v3 as select age as x, name as x from users`, `column "x" specified more than once`},
		{"v4", `create view v4 as select age + 1, age + 2 from users`, `column "?column?" specified more than once`},
		{"v5", `create view v5 as select u.id, w.id from users u join users w on w.id = u.id`, `column "id" specified more than once`},
		{"v6", `create view v6 as select * from users u join users w on w.id = u.id`, `column "id" specified more than once`},
		{"v7", `create or replace view v7 as select min(age), min(name) from users`, `column "min" specified more than once`},
	} {
		wantErr(t, d, c.q, c.want)
		if d.e.View(c.name) != nil {
			t.Errorf("%s: a refused view was stored", c.q)
		}
	}

	// CREATE OR REPLACE over an existing view: refused, and the old
	// definition stays.
	exec(t, d, `create view ok as select min(age) from users`)
	wantErr(t, d, `create or replace view ok as select min(age), min(name) from users`, `column "min" specified more than once`)
	if res := exec(t, d, `select * from ok`); !reflect.DeepEqual(res.Cols, []string{"min"}) {
		t.Fatalf("ok after refused replace: cols %v", res.Cols)
	}

	// AS gives each column its own name.
	exec(t, d, `create view fine as select min(age) as youngest, min(name) as first from users`)
	if res := exec(t, d, `select youngest, first from fine`); !reflect.DeepEqual(res.Rows, [][]any{{int64(28), "ada"}}) {
		t.Fatalf("fine: %v", res.Rows)
	}

	// A view stored with a repeated name keeps opening: SELECT * reads
	// both columns and a by-name reference is ambiguous, as a derived
	// table with repeated names is in Postgres.
	if err := d.e.CreateView("legacy", "select min(age), min(name) from users", false); err != nil {
		t.Fatal(err)
	}
	res := exec(t, d, `select * from legacy`)
	if !reflect.DeepEqual(res.Cols, []string{"min", "min"}) || !reflect.DeepEqual(res.Rows, [][]any{{int64(28), "ada"}}) {
		t.Fatalf("legacy: cols %v rows %v", res.Cols, res.Rows)
	}
	wantErr(t, d, `select min from legacy`, `ambiguous`)
}

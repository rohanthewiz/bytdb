package sql

// N-138: RETURNING of UPDATE ... FROM and DELETE ... USING reads the
// FROM / USING tables, in execution and in Describe. It resolved
// against the target alone, so RETURNING b.w failed with 42P01.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rohanthewiz/bytdb"
)

func TestN138ReturningJoined(t *testing.T) {
	d := openDB(t)
	exec(t, d, `create table p (id int primary key, v int)`)
	exec(t, d, `create table b (id int primary key, w int, tag text)`)
	exec(t, d, `insert into p values (1, 10), (2, 20), (3, 30)`)
	exec(t, d, `insert into b values (1, 100, 'a'), (2, 200, 'b'), (4, 400, 'd')`)

	// Describe sees the joined scope: * is the target's columns, then
	// the FROM item's.
	st, err := d.Prepare(`update p set v = v + b.w from b where b.id = p.id and b.w > $1 returning *, b.tag`)
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.DescribeParams(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(info.Cols, ","); got != "id,v,id,w,tag,tag" {
		t.Errorf("describe cols %s", got)
	}
	wantTypes := []bytdb.ColType{bytdb.TInt, bytdb.TInt, bytdb.TInt, bytdb.TInt, bytdb.TString, bytdb.TString}
	if !equalTypes(info.Types, wantTypes) || !equalTypes(info.Params, []bytdb.ColType{bytdb.TInt}) {
		t.Errorf("describe types %v params %v", info.Types, info.Params)
	}

	// UPDATE reports the updated target row beside its match.
	res := exec(t, d, `update p set v = v + b.w from b where b.id = p.id returning p.id, b.w, p.v, b.tag || '!'`)
	want := [][]any{{int64(1), int64(100), int64(110), "a!"}, {int64(2), int64(200), int64(220), "b!"}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("update returning: %v", res.Rows)
	}
	// DELETE reports the deleted row as it was, and a subquery sees the
	// statement's starting state.
	res = exec(t, d, `delete from p x using b where b.id = x.id returning x.id, b.w, (select count(*) from p)`)
	want = [][]any{{int64(1), int64(100), int64(3)}, {int64(2), int64(200), int64(3)}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("delete returning: %v", res.Rows)
	}
	// Without FROM / USING, RETURNING is the target alone as before.
	res = exec(t, d, `update p set v = 0 returning *`)
	if !reflect.DeepEqual(res.Rows, [][]any{{int64(3), int64(0)}}) {
		t.Fatalf("plain update returning: %v", res.Rows)
	}
}

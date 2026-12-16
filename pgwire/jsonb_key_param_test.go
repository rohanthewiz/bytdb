package pgwire_test

// N-131: jsonb's key-existence operators describe their placeholder as
// the key type Postgres gives it (text for ?, text[] for ?| and ?&),
// not as the left operand's jsonb. pgx encodes an argument by the
// described OID, so a jsonb description sent the key 'a' as json input
// and the statement failed with 22P02.

import (
	"context"
	"testing"
)

func TestJSONBKeyOperatorParams(t *testing.T) {
	c := connect(t, startServer(t))
	ctx := context.Background()
	if _, err := c.Exec(ctx, `create table xf (id int primary key, doc jsonb)`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `insert into xf values (1, '{"a": 1}'), (2, '{"b": 2}'), (3, '{"a": 1, "b": 2}')`); err != nil {
		t.Fatal(err)
	}
	const oidText, oidTextArray, oidJSONB = 25, 1009, 3802
	cases := []struct {
		q       string
		arg     any
		wantOID uint32
		want    []int32
	}{
		{`select id from xf where doc ? $1 order by id`, "a", oidText, []int32{1, 3}},
		{`select id from xf where doc ?| $1 order by id`, []string{"a", "b"}, oidTextArray, []int32{1, 2, 3}},
		{`select id from xf where doc ?& $1 order by id`, []string{"a", "b"}, oidTextArray, []int32{3}},
		// The same operators inside a general expression (a Cond leaf).
		{`select id from xf where (doc ? $1) = true order by id`, "b", oidText, []int32{2, 3}},
		{`select id from xf where not (doc ?& $1) order by id`, []string{"a", "b"}, oidTextArray, []int32{1, 2}},
		// @> and <@ still take a document.
		{`select id from xf where doc @> $1 order by id`, `{"b": 2}`, oidJSONB, []int32{2, 3}},
	}
	for _, tc := range cases {
		sd, err := c.PgConn().Prepare(ctx, "", tc.q, nil)
		if err != nil {
			t.Fatalf("%s: prepare: %v", tc.q, err)
		}
		if len(sd.ParamOIDs) != 1 || sd.ParamOIDs[0] != tc.wantOID {
			t.Errorf("%s: param OIDs %v, want [%d]", tc.q, sd.ParamOIDs, tc.wantOID)
		}
		rows, err := c.Query(ctx, tc.q, tc.arg)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		var got []int32
		for rows.Next() {
			var id int32
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if err := rows.Err(); err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
				break
			}
		}
	}
}

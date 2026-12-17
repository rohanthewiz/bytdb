package sql

import (
	"fmt"
	"testing"
)

// TestN132ScalarElement: -> and ->> with 0 or -1 return a jsonb
// scalar itself, on the walk path and on the decode path (jsonbWalk
// off), while #> keeps treating a scalar as a scalar.
func TestN132ScalarElement(t *testing.T) {
	cases := []struct{ q, want string }{
		{`select ('"s"'::jsonb -> 0)::text`, `"s"`},
		{`select ('"s"'::jsonb -> -1)::text`, `"s"`},
		{`select '"s"'::jsonb ->> 0`, "s"},
		{`select ('"s"'::jsonb -> 1) is null`, "true"},
		{`select ('"s"'::jsonb -> -2) is null`, "true"},
		{`select ('null'::jsonb -> 0)::text`, "null"},
		{`select ('null'::jsonb ->> 0) is null`, "true"},
		{`select ('{"a":"s"}'::jsonb -> 'a' -> 0)::text`, `"s"`},
		{`select ('{"a":1}'::jsonb -> 0) is null`, "true"},
		{`select ('"s"'::jsonb #> '{0}') is null`, "true"},
		{`select jsonb_array_element('[1,2]', 1)::text`, "2"},
		{`select jsonb_array_element_text('["x",2]', 0)`, "x"},
		{`select jsonb_array_element('"s"', -1)::text`, `"s"`},
	}
	prev := jsonbWalk
	defer func() { jsonbWalk = prev }()
	for _, walk := range []bool{true, false} {
		jsonbWalk = walk
		d := openDB(t)
		for _, c := range cases {
			if got := fmt.Sprint(exec(t, d, c.q).Rows[0][0]); got != c.want {
				t.Errorf("walk %v: %s = %s, want %s", walk, c.q, got, c.want)
			}
		}
	}
}

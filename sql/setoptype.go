package sql

// setoptype.go: the output column types of a set-operation chain —
// UNION, INTERSECT and EXCEPT, and VALUES, which the parser lowers to
// UNION ALL (N-070).
//
// Each arm of a chain is typed on its own, so without a resolution
// step the arms disagree: SELECT 1 UNION SELECT 1.5 had an int first
// arm and a numeric second, the combined column took the first arm's
// type, and the wire encoder then refused the 1.5 row after the first
// row had already been sent. Postgres resolves the arms to one common
// type first (parse_coerce.c, select_common_type) and casts every arm
// to it. bytdb does the same, in one function shared by the three
// places that need the answer:
//
//	execUnion ────────┐   result Types per arm, from execution
//	describeSelect ───┼──▶ setOpTypes ──▶ one type per column
//	typer.sel ────────┘   static types (may be "" = undetermined)
//
// All three must agree, or Describe would promise one OID and the rows
// would carry another. The rules, column by column:
//
//  1. Text is adoptable. An untyped literal ('5', NULL) types as text,
//     and so does a real text column; both take the type the other
//     arms settle on, as an unknown literal does in Postgres. This is
//     how bytdb already treated a later arm against a typed first arm
//     (VALUES ('a'::citext), ('A') is two citexts). It now applies to
//     the first arm as well: SELECT '5' UNION SELECT 1 is two
//     integers. Postgres would refuse a real text column here (42804),
//     but bytdb has never told the two apart at this level, and a
//     value that does not parse still fails with invalid input.
//  2. Equal types stay as they are.
//  3. Numbers widen along Postgres's implicit casts: integer → numeric
//     → double precision. date widens to timestamp, and bit to bit
//     varying.
//  4. Anything else (boolean against integer, uuid against date,
//     money against numeric) is refused up front with Postgres's
//     wording and SQLSTATE 42804, rather than failing mid-stream.
//
// Every arm is then converted to the resolved types by
// convertSetOpArm, with the same casts an explicit ::type would apply.

import (
	"slices"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// setOpTypes resolves a set-operation chain's output column types.
// arms[0] holds the first operand's column types and arms[i] (i ≥ 1)
// those of the chain's arm ops[i-1], which names the operation in a
// refusal. All rows of arms have the same width (the caller checks).
//
// strict picks between the two callers' needs. Execution and Describe
// pass true: every type is known, and a mismatch is an error. The
// typed bind pass passes false: its types may be "" (undetermined), a
// column with any "" resolves to "", and a mismatch resolves to ""
// too, leaving the executor to report it in its own words. The bind
// pass is strict only where it is sure.
func setOpTypes(arms [][]bytdb.ColType, ops []SetOp, strict bool) ([]bytdb.ColType, error) {
	if len(arms) == 0 {
		return nil, nil
	}
	width := len(arms[0])
	out := make([]bytdb.ColType, width)
	for c := 0; c < width; c++ {
		var res bytdb.ColType // "" until a non-text arm is seen
		undetermined := false
		for i, arm := range arms {
			if c >= len(arm) {
				undetermined = true
				continue
			}
			t := arm[c]
			switch {
			case t == "":
				undetermined = true
				continue
			case t == bytdb.TString:
				continue // rule 1: text adopts the others' type
			case res == "" || t == res:
				res = t // rule 2 (and the first typed arm)
				continue
			}
			wider, ok := widerSetOpType(res, t)
			if !ok {
				if !strict {
					undetermined = true
					break
				}
				op := SetUnion
				if i > 0 && i-1 < len(ops) {
					op = ops[i-1]
				}
				// Postgres names the types in the order the arms give
				// them: the type resolved so far, then the arm's own.
				return nil, serr.New(op.String() + " types " + pgTypeName(res) +
					" and " + pgTypeName(t) + " cannot be matched")
			}
			res = wider
		}
		switch {
		case undetermined:
			out[c] = ""
		case res == "":
			out[c] = bytdb.TString // every arm was text (or NULL)
		default:
			out[c] = res
		}
	}
	return out, nil
}

// widerSetOpType is rule 3: the type two different, non-text arm types
// resolve to, where Postgres has an implicit cast from one to the
// other. ok is false where it has none.
func widerSetOpType(a, b bytdb.ColType) (bytdb.ColType, bool) {
	// Postgres's numeric category orders int2 < int4 < int8 < numeric
	// < float4 < float8, and each implicitly casts to every later one.
	// bytdb has one integer and one float, so the ladder is three rungs.
	rank := func(t bytdb.ColType) int {
		switch t {
		case bytdb.TInt:
			return 0
		case bytdb.TNumeric:
			return 1
		case bytdb.TFloat:
			return 2
		}
		return -1
	}
	if ra, rb := rank(a), rank(b); ra >= 0 && rb >= 0 {
		if ra > rb {
			return a, true
		}
		return b, true
	}
	pair := func(x, y bytdb.ColType) bool { return (a == x && b == y) || (a == y && b == x) }
	switch {
	// date widens to either timestamp kind, and a timestamp without
	// time zone to timestamptz, the category's preferred type (N-124).
	case pair(bytdb.TDate, bytdb.TTimestamp), pair(bytdb.TTimestampNTZ, bytdb.TTimestamp):
		return bytdb.TTimestamp, true
	case pair(bytdb.TDate, bytdb.TTimestampNTZ):
		return bytdb.TTimestampNTZ, true
	case pair(bytdb.TBit, bytdb.TVarBit):
		return bytdb.TVarBit, true
	}
	return "", false
}

// convertSetOpArm converts one arm's rows from the arm's own column
// types to the chain's resolved types (setOpTypes), and sets the arm's
// Types to match. Only the conversions setOpTypes can ask for occur:
//
//	text      → anything   coerceLit, as an unknown literal resolves
//	                        (a string that does not parse is an error)
//	int       → numeric    exact
//	int       → float8     float64(n)
//	numeric   → float8     nearest float, NaN and ±Infinity kept
//	date      → timestamp  midnight UTC, infinities kept (either kind)
//	timestamp → timestamptz the same microseconds (N-124)
//	bit       → varbit     the same '0'/'1' text; only the type changes
//
// The casts go through castValFrom, so a union arm converts exactly as
// the same value written with an explicit ::type would.
//
// Rows are copied before they change, never written in place: an
// arm's rows can be a CTE's materialized rows (SELECT * FROM cte), and
// another reference to that CTE in the same statement must still see
// the CTE's own values. Copying costs an allocation per converted row
// and only on chains whose arms disagree.
func convertSetOpArm(types []bytdb.ColType, arm *Result) error {
	type conv struct {
		col      int
		from, to bytdb.ColType
		cast     string // the ::type spelling castValFrom takes; "" for coerceLit or no value change
	}
	var convs []conv
	for c, to := range types {
		if c >= len(arm.Types) {
			break
		}
		from := arm.Types[c]
		if from == to || !concrete(to) {
			continue
		}
		cv := conv{col: c, from: from, to: to}
		if from != bytdb.TString {
			switch to {
			case bytdb.TNumeric:
				cv.cast = "numeric"
			case bytdb.TFloat:
				cv.cast = "float8"
			case bytdb.TTimestamp:
				cv.cast = "timestamptz"
			case bytdb.TTimestampNTZ:
				cv.cast = "timestamp" // from a date: its midnight
			}
		}
		convs = append(convs, cv)
	}
	if len(convs) == 0 {
		return nil
	}
	newTypes := slices.Clone(arm.Types)
	for _, cv := range convs {
		newTypes[cv.col] = cv.to
	}
	arm.Types = newTypes
	var rows [][]any // arm.Rows, copied on the first row that changes
	for r, row := range arm.Rows {
		var out []any // row, copied on its first changed value
		for _, cv := range convs {
			v := row[cv.col]
			if v == nil {
				continue
			}
			var nv any
			switch {
			case cv.from == bytdb.TString:
				// Rule 1. The target is a real non-text type here, since
				// from != to; text against citext lands here too and
				// becomes citext, as VALUES ('a'::citext), ('A') did. A
				// non-string value in a text column (none is expected)
				// is left alone.
				s, ok := v.(string)
				if !ok {
					continue
				}
				var err error
				if nv, err = coerceLit(s, cv.to); err != nil {
					return err
				}
			case cv.cast != "":
				var err error
				if nv, err = castValFrom(nil, v, cv.from, cv.cast); err != nil {
					return err
				}
			default:
				continue // bit → varbit: the value is already right
			}
			if out == nil {
				out = slices.Clone(row)
			}
			out[cv.col] = nv
		}
		if out != nil {
			if rows == nil {
				rows = slices.Clone(arm.Rows)
			}
			rows[r] = out
		}
	}
	if rows != nil {
		arm.Rows = rows
	}
	return nil
}

// chainOps lists a chain's operations in arm order, for setOpTypes's
// refusal wording.
func chainOps(arms []UnionArm) []SetOp {
	ops := make([]SetOp, len(arms))
	for i, a := range arms {
		ops[i] = a.Op
	}
	return ops
}

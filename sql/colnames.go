package sql

import "strings"

// colnames.go: the implicit name of an output column (N-087).
//
// A select-list expression with no AS takes the name Postgres's
// FigureColnameInternal (parse_target.c) gives it. Each rule yields a
// name and a strength, and a wrapper decides by the strength of what it
// wraps:
//
//	expression                          name               strength
//	----------------------------------  -----------------  --------
//	column reference                    the column's       2
//	function call, aggregate, window    the call's name    2
//	  (as written: position, every)
//	ARRAY[...], ARRAY(SELECT ...)       array              2
//	e[i] subscript                      e's name           e's
//	(SELECT x ...) scalar subquery      its output's name  2
//	x::type, CAST(x AS type), type 'x'  x's name if its strength is 2,
//	                                    else the type's    1
//	CASE ... ELSE e END                 e's name if its strength is 2,
//	                                    else "case"        1
//	anything else (operators, literals) ?column?           0
//
// So 1::bool is bool, n::text is n, (select amt ...) is amt, and
// case when ... else n end is n while case ... else 0 end is case. A
// cast's type is named the way Postgres's grammar spells it, its last
// name without modifiers: int4 for int and integer, float8 for double
// precision, numeric for numeric(5,2), interval for any interval form,
// text for text[] (castName).

// figureName is an expression's implicit column name and the strength
// of that name (see the table above).
func figureName(e Expr) (string, int) {
	switch n := e.(type) {
	case *ExCol:
		return n.Col.Name, 2
	case *ExFunc:
		// A citext version (replace~ci, N-068), a type overload
		// (extract~date, N-065) or another internal variant names its
		// column as the call was written.
		return funcDisplayName(n.Name), 2
	case *ExAgg:
		return n.Fn.name(), 2 // sum(a*b) names its column "sum", as Postgres does
	case *ExWindow:
		return n.fnName(), 2
	case *exWinRef:
		return n.name, 2
	case *exUpAgg:
		return n.call.Fn.name(), 2 // named as the call it stands for
	case *ExArray:
		return "array", 2 // ARRAY[...] is named like a function call
	case *ExIndex:
		return figureName(n.E) // a[1] is named a, as Postgres's A_Indirection (N-097)
	case *ExSub:
		if n.Sel != nil {
			return subqueryName(n.Sel), 2
		}
	case *ExCase:
		if n.OpLowered {
			break // IS TRUE, IS DISTINCT FROM: operators, unnamed
		}
		if name, s := figureName(n.Else); s > 1 {
			return name, s
		}
		return "case", 1
	case *ExCast:
		if n.Func != "" {
			return n.Func, 2 // int8(x) is named int8, as the call it was written as
		}
		if n.SignFold {
			break // -1::int is -(1::int) to Postgres: an operator, unnamed
		}
		if name, s := figureName(n.E); s > 1 {
			return name, s
		}
		return castName(n.Type), 1
	case *ExArith:
		if n.Fn != "" {
			return n.Fn, 2 // array_append(...) typed as || (N-090)
		}
	case *ExLit:
		if n.Name != "" {
			return n.Name, 2 // current_date, a folded pg_typeof(...)
		}
	}
	return "?column?", 0
}

// subqueryName is a scalar subquery's column name: its single output
// column's, which for a set-operation chain is its first arm's. A *
// output is left unnamed (?column?), which Postgres would name after
// the star's first column.
func subqueryName(s *Select) string {
	if s.Star || len(s.Items) == 0 {
		return "?column?"
	}
	it := s.Items[0]
	switch {
	case it.As != "":
		return it.As
	case it.Agg != AggNone:
		return it.Agg.name()
	case it.IsLit:
		return it.LitName
	case it.Ex != nil:
		name, _ := figureName(it.Ex)
		return name
	case it.Star:
		return "?column?"
	}
	return it.Col.Name
}

// castName is the column name a cast to typ falls back to: the type's
// name as Postgres's grammar normalizes it, without modifiers or array
// brackets (::text[] is named text, as in Postgres).
func castName(typ string) string {
	typ = strings.TrimSuffix(typ, "[]")
	if i := strings.IndexAny(typ, "( "); i >= 0 {
		typ = typ[:i] // numeric(5,2), bit(4), interval day to second
	}
	switch typ {
	case "int", "integer", "int4":
		return "int4"
	case "bigint", "int8":
		return "int8"
	case "smallint", "int2":
		return "int2"
	case "real", "float4":
		return "float4"
	case "float", "float8", "double":
		return "float8"
	case "boolean", "bool":
		return "bool"
	case "decimal", "dec", "numeric":
		return "numeric"
	case "char", "character", "bpchar":
		return "bpchar"
	case "varchar":
		return "varchar"
	case "varbit":
		return "varbit"
	}
	if strings.HasPrefix(typ, "interval") {
		return "interval"
	}
	return typ
}

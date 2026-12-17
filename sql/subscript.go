package sql

import (
	"strconv"
	"strings"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// subscript.go: E[i], array and vector subscripts (N-097).
//
// bytdb's one array type is text[], held as an array literal's text
// ("{a,b}"), and the system catalog keeps Postgres's vector columns as
// text too. A subscript's meaning therefore depends on what is being
// subscripted, which only the typing pass can tell, so the pass decides
// and records it on the ExIndex node:
//
//	subscripted                        kind       base  element
//	---------------------------------  ---------  ----  ------------------
//	a text[] value                     idxArray   1     text, or the type an
//	                                                    ARRAY[...]'s elements
//	                                                    resolved to
//	pg_constraint.conkey, confkey;     idxArray   1     bigint (int2[]
//	pg_proc.proallargtypes                              and oid[] in PG)
//	pg_proc.proargtypes (oidvector),   idxVector  0     bigint
//	pg_index.indkey, pg_trigger.tgattr
//	  (int2vector): "23 25"
//	anything else                      refused: cannot subscript type text
//	                                   because it does not support
//	                                   subscripting (42804)
//
// As in Postgres, an index outside the bounds or a NULL array or index
// gives NULL; slices (a[1:2]) and multi-dimensional arrays do not exist
// here. psql 17's \df name argtype joins pg_type on p.proargtypes[0].

// idxKind is ExIndex.Kind.
type idxKind uint8

const (
	idxUndecided idxKind = iota // not typed: evaluation refuses it
	idxArray                    // a 1-based array literal, "{a,b}"
	idxVector                   // a 0-based int2vector/oidvector, "23 25"
)

// catalogSubscripts are the system-table columns whose text holds an
// array or a vector, keyed by "table.column", with how they subscript.
var catalogSubscripts = map[string]idxKind{
	"pg_proc.proargtypes":    idxVector,
	"pg_index.indkey":        idxVector,
	"pg_trigger.tgattr":      idxVector,
	"pg_constraint.conkey":   idxArray,
	"pg_constraint.confkey":  idxArray,
	"pg_proc.proallargtypes": idxArray,
}

// subscriptKind decides how e, of static type et, subscripts: the kind
// and the element type. ok is false when e cannot be subscripted.
func subscriptKind(e Expr, et bytdb.ColType, ts *tscope) (idxKind, bytdb.ColType, bool) {
	if c, ok := e.(*ExCol); ok {
		if table, ok := ts.colTable(c.Col); ok {
			if k, ok := catalogSubscripts[table+"."+c.Col.Name]; ok {
				return k, bytdb.TInt, true // every catalog vector holds oids or attnums
			}
		}
	}
	if et != bytdb.TTextArray {
		return idxUndecided, "", false
	}
	// A constructor or an array || knows its elements' type, which the
	// element's text converts back to: (ARRAY[1, 2])[1] + 1 is 2.
	elem := bytdb.TString
	if et := arrayOperandElem(e); subElemTypes[et] != "" {
		elem = et
	}
	return idxArray, elem, true
}

// subElemTypes maps the element types a subscript converts its text
// element back to onto their cast names. Others stay text.
var subElemTypes = map[bytdb.ColType]string{
	bytdb.TString: "text", bytdb.TInt: "bigint", bytdb.TNumeric: "numeric",
	bytdb.TFloat: "float8", bytdb.TBool: "boolean", bytdb.TDate: "date",
	bytdb.TTimestamp: "timestamptz", bytdb.TTimestampNTZ: "timestamp", bytdb.TUUID: "uuid",
	bytdb.TInterval: "interval", bytdb.TMoney: "money",
}

// colTable is the name of the table a column reference resolves to,
// innermost scope first, when that table is a system table (virtual):
// a stored table that happens to be called pg_index never matches.
func (ts *tscope) colTable(c ColRef) (string, bool) {
	for s := ts; s != nil; s = s.outer {
		if s.sc == nil {
			continue
		}
		ord, err := s.sc.resolve(c)
		if err != nil {
			continue
		}
		st := s.sc.tables[s.sc.tableOf(ord)]
		if st.rows == nil || st.fn != nil {
			return "", false
		}
		return st.desc.Name, true
	}
	return "", false
}

// subscript types E[Idx]: the index is an integer (an untyped literal
// reads as one, a numeric or float rounds to one, as Postgres casts
// it), and the subscripted expression decides the kind and the element
// type (subscriptKind). The result's type is the element's.
func (t *typer) subscript(n *ExIndex, ts *tscope) (Expr, bytdb.ColType, error) {
	sub, st, err := t.expr(n.E, ts)
	if err != nil {
		return nil, "", err
	}
	idx, it, err := t.expr(n.Idx, ts)
	if err != nil {
		return nil, "", err
	}
	switch it {
	case bytdb.TInt, tyNull, "":
	case tyUnknown:
		if idx, err = t.coerceTo(idx, bytdb.TInt); err != nil {
			return nil, "", err
		}
	case bytdb.TNumeric, bytdb.TFloat:
		idx = &ExCast{E: idx, Type: "int", From: it}
	default:
		return nil, "", serr.New("array subscript must have type integer")
	}
	kind, elem, ok := subscriptKind(sub, st, ts)
	if !ok {
		if concrete(st) {
			return nil, "", serr.New("cannot subscript type " + pgTypeName(st) + " because it does not support subscripting")
		}
		// Not typed here (an untyped literal, a placeholder): left
		// undecided, which evaluation refuses.
		if sub == n.E && idx == n.Idx {
			return n, "", nil
		}
		return &ExIndex{E: sub, Idx: idx}, "", nil
	}
	return &ExIndex{E: sub, Idx: idx, Kind: kind, Elem: elem}, elem, nil
}

// evalSubscript evaluates a typed subscript: v is the subscripted
// value, i the index.
func evalSubscript(env *exEnv, n *ExIndex, v, i any) (any, error) {
	if v == nil || i == nil {
		return nil, nil
	}
	idx, ok := i.(int64)
	if !ok {
		return nil, serr.New("array subscript must have type integer")
	}
	s, ok := v.(string)
	if !ok {
		return nil, serr.New("cannot subscript a non-array value")
	}
	var elem any
	switch n.Kind {
	case idxVector:
		fields := strings.Fields(s)
		if idx < 0 || idx >= int64(len(fields)) {
			return nil, nil
		}
		elem = fields[idx]
	case idxArray:
		elems, err := bytdb.ParseTextArray(s)
		if err != nil {
			return nil, err
		}
		if idx < 1 || idx > int64(len(elems)) {
			return nil, nil
		}
		if elem = elems[idx-1]; elem == nil {
			return nil, nil // a NULL element
		}
	default:
		return nil, serr.New("array subscripts are not supported")
	}
	if n.Elem == bytdb.TInt {
		str, _ := elem.(string)
		return strconv.ParseInt(str, 10, 64)
	}
	if name := subElemTypes[n.Elem]; name != "" && name != "text" {
		return castVal(env, elem, name)
	}
	return elem, nil
}

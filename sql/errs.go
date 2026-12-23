package sql

// errs.go: the SQL layer's classified errors (deep-look D-56). Each
// keeps Postgres's message, naming what is missing, and matches the
// bytdb sentinel under errors.Is, so embedders branch on
// errors.Is(err, bytdb.ErrNoSuchTable) rather than on message text,
// and the wire server maps the SQLSTATE the same way.

import (
	"errors"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// noSuchTable is the undefined-table error (42P01).
func noSuchTable(name string) error {
	return bytdb.KindErr(1, `relation "`+name+`" does not exist`,
		[]error{bytdb.ErrNoSuchTable}, "table", name)
}

// noSuchColumn is the undefined-column error (42703); table may be ""
// when the reference had no qualifier to name.
func noSuchColumn(table, column string) error {
	fields := []string{"column", column}
	if table != "" {
		fields = []string{"table", table, "column", column}
	}
	return bytdb.KindErr(1, bytdb.ColumnMissingMsg(table, column),
		[]error{bytdb.ErrNoSuchColumn}, fields...)
}

// notInFrom is the error for a qualifier that names no table of the
// scope it is read in. It is a type so that outsideJoin can tell it, and
// the name, from any other error.
type notInFrom struct{ table string }

func (e *notInFrom) Error() string { return "no such table in FROM" }

// noTableInFrom is a notInFrom with the name attached for the reader.
func noTableInFrom(table string) error {
	se := serr.SErrFromErr(&notInFrom{table})
	se.AppendKeyValPairs("table", table)
	se.AppendCallerContext(serr.FrameLevels.FrameLevel3) // our caller's line, as bytdb.KindErr's
	return se
}

// outsideJoin rewords the failure of an ON condition that names a table
// of its FROM which its join does not have (sc is the whole FROM's
// scope; the condition was read in its onScope):
//
//	FROM a, c JOIN d ON d.id = a.id     the join is of c and d
//
// "No such table in FROM" would send the reader looking for a table that
// is plainly there, so this says what Postgres does. Any other error is
// returned as it is. Postgres's code is 42P01, not the 42P10 it gives
// the same words for a function's arguments (typeTargetFuncs).
func (sc *scope) outsideJoin(err error) error {
	var nf *notInFrom
	if err == nil || !errors.As(err, &nf) {
		return err
	}
	if _, missing := sc.table(nf.table); missing != nil {
		return err
	}
	return bytdb.KindErr(1, `invalid reference to FROM-clause entry for table "`+nf.table+`"`,
		[]error{bytdb.ErrNoSuchTable},
		"detail", `There is an entry for table "`+nf.table+`", but it cannot be referenced from this part of the query.`)
}

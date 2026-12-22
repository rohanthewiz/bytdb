// Package book keeps the bytdb book (docs/book) true. The chapters live in
// src/ as Markdown whose examples carry annotations; the test runs every
// annotated example against the working tree, puts the real output under it,
// and compares the result with the published page:
//
//	src/NN-name.md ──► run the examples ──► Markdown with real output
//	                                           │
//	                        go test ───────────┴─ must equal docs/book/NN-name.md
//	                        go test -update ───── writes docs/book/NN-name.md
//
// So edit src/, never docs/book. The one exception is docs/book/toolshed.sql,
// the sample database, which has no generated parts and is kept only there.
//
// # Annotations
//
// An annotation follows the language on a code block's opening line. Blocks
// without one are copied through and not run.
//
//	sql run               run by the bytdb shell; the output is shown below
//	    mode=duckbox      in another output mode (default box)
//	    db=NAME           on another file (default shed.db)
//	sql refused           not shown; bytdb must refuse every line. For lists
//	                      of what is unsupported, which go stale silently
//	go run                a whole program
//	go frag=KIND          the body of main, with imports added. KIND says what
//	                      is open: eng (e, a *bytdb.Engine), sql (e, and db, a
//	                      *sql.DB of bytdb's sql package), std (db, a
//	                      database/sql.DB) or none. Functions and types that
//	                      start in column 0 move out of main
//	go check=KIND         like frag, but only compiled
//	go file=NAME          written to app/NAME for later sh blocks to build
//	sh run                run by bash, with bytdb and bytdbd on the PATH
//
//	quiet                 run, output not shown; it must not report an error
//	hidden                run, nothing shown; it must print nothing, so a
//	                      hidden block doubles as an assertion
//
// A line ending in //hide, --hide or #hide runs but is not shown.
//
// The examples of one chapter share a directory and run in order. A chapter
// that starts with a "seed" comment finds the tool shed in shed.db. Shell
// blocks can call wait_for COMMAND and stop_server PIDFILE (see helpers).
//
// The ports the book mentions are swapped for free ones when an example runs,
// and swapped back in its output.
package book

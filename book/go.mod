module github.com/rohanthewiz/bytdb/book

go 1.26.1

require (
	github.com/jackc/pgx/v5 v5.10.0
	github.com/rohanthewiz/bytdb v0.28.0
	github.com/rohanthewiz/bytdb/pgwire v0.0.0
)

require (
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/mattn/go-runewidth v0.0.31 // indirect
	github.com/peterh/liner v1.2.3 // indirect
	github.com/rohanthewiz/btypedb v0.12.1 // indirect
	github.com/rohanthewiz/serr v1.4.0 // indirect
	github.com/tidwall/btype v0.3.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/term v0.47.0 // indirect
	golang.org/x/text v0.29.0 // indirect
)

// The shell and the server, which the shell examples run.
tool (
	github.com/rohanthewiz/bytdb/pgwire/cmd/bytdb
	github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd
)

// Never released or installed, so the replaces cost nothing and keep the
// book's examples on the working tree even with GOWORK=off (the difftest
// pattern).
replace github.com/rohanthewiz/bytdb => ..

replace github.com/rohanthewiz/bytdb/pgwire => ../pgwire

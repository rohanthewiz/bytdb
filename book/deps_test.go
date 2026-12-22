package book

// The examples are compiled in a throwaway module that borrows this one's
// go.mod and go.sum (see compileGo). Nothing else here imports what they
// need, so these blank imports are what makes `go mod tidy` keep it.
import (
	_ "github.com/jackc/pgx/v5"
	_ "github.com/rohanthewiz/bytdb"
	_ "github.com/rohanthewiz/bytdb/pgwire"
	_ "github.com/rohanthewiz/bytdb/replicate"
	_ "github.com/rohanthewiz/bytdb/replicate/s3"
	_ "github.com/rohanthewiz/bytdb/stdlib"
)

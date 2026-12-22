<!-- Generated from book/src/25-a-small-application.md, which is the file to edit; then: cd book && go test -update -->

# 25. A small application

Let us put the pieces together. We will build the tool shed's lending desk: a small
web service that lists the tools, lends them and takes them back. It uses nothing but
Go's standard library and bytdb.

Make a folder and a module:

```sh
mkdir shed && cd shed
go mod init shed
go get github.com/rohanthewiz/bytdb
```

There will be three files: one for the data, one for the web, and one for tests.

## The data

All SQL lives in `store.go`. The rest of the program calls its methods and never sees
a query:

```go
package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rohanthewiz/bytdb"
	_ "github.com/rohanthewiz/bytdb/stdlib"
)

// Errors that the web layer turns into status codes. The store does not
// know about HTTP, and the handlers do not know about SQL.
var (
	ErrNotFound = errors.New("not found")
	ErrOut      = errors.New("that tool is already out")
)

// The schema is safe to run at every start. See chapter 19 for what to do
// when it has to change.
const schema = `
CREATE TABLE IF NOT EXISTS tools (
	id   serial PRIMARY KEY,
	name text NOT NULL UNIQUE,
	fee  numeric(6,2) NOT NULL CHECK (fee >= 0)
);
CREATE TABLE IF NOT EXISTS loans (
	id       serial PRIMARY KEY,
	tool_id  int  NOT NULL REFERENCES tools (id),
	borrower text NOT NULL CHECK (borrower <> ''),
	lent     date NOT NULL DEFAULT current_date,
	returned date CHECK (returned >= lent)
);
CREATE INDEX IF NOT EXISTS loans_tool ON loans (tool_id, returned);`

type Store struct{ db *sql.DB }

func OpenStore(dsn string) (*Store, error) {
	db, err := sql.Open("bytdb", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

type Tool struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Fee  string `json:"fee"` // text, so that 5.50 stays exact
	Out  bool   `json:"out"`
}

func (s *Store) AddTool(ctx context.Context, name, fee string) (id int, err error) {
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO tools (name, fee) VALUES ($1, $2) RETURNING id`, name, fee).Scan(&id)
	return id, err
}

func (s *Store) Tools(ctx context.Context) ([]Tool, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, t.name, t.fee,
		       EXISTS (SELECT 1 FROM loans l WHERE l.tool_id = t.id AND l.returned IS NULL)
		FROM tools t ORDER BY t.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tools := []Tool{} // not nil, so that JSON shows [] and not null
	for rows.Next() {
		var t Tool
		if err := rows.Scan(&t.ID, &t.Name, &t.Fee, &t.Out); err != nil {
			return nil, err
		}
		tools = append(tools, t)
	}
	return tools, rows.Err()
}

// Lend records a loan. The check and the insert share one transaction. In
// the default mode bytdb runs one writer at a time, so nobody can take the
// tool between the two. (With concurrent_writes, this would need a
// serializable transaction and a retry loop; see chapter 17.)
func (s *Store) Lend(ctx context.Context, toolID int, borrower string) (loanID int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() // has no effect after Commit

	var out bool
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM loans WHERE tool_id = $1 AND returned IS NULL)`, toolID).Scan(&out)
	if err != nil {
		return 0, err
	}
	if out {
		return 0, ErrOut
	}
	err = tx.QueryRowContext(ctx,
		`INSERT INTO loans (tool_id, borrower) VALUES ($1, $2) RETURNING id`, toolID, borrower).Scan(&loanID)
	if errors.Is(err, bytdb.ErrForeignKey) {
		return 0, ErrNotFound // the foreign key tells us there is no such tool
	}
	if err != nil {
		return 0, err
	}
	return loanID, tx.Commit()
}

// Return closes a loan and gives the charge: the fee for each day, and for
// at least one day. A single statement needs no explicit transaction.
func (s *Store) Return(ctx context.Context, loanID int) (charge string, err error) {
	err = s.db.QueryRowContext(ctx, `
		UPDATE loans l SET returned = current_date
		FROM tools t
		WHERE t.id = l.tool_id AND l.id = $1 AND l.returned IS NULL
		RETURNING greatest(l.returned - l.lent, 1) * t.fee`, loanID).Scan(&charge)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return charge, err
}
```

You have met everything in there. The table's own rules do much of the work: the
unique name, the fee that cannot be negative and the tool that must exist.

## The web

`main.go` translates between HTTP and the store:

```go
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/rohanthewiz/bytdb"
)

// feePattern matches what a numeric(6,2) column can hold. The table would
// refuse anything else too, but here we can say plainly what is wrong.
var (
	feePattern = regexp.MustCompile(`^\d{1,4}(\.\d{1,2})?$`)
	errFee     = errors.New("fee must be an amount such as 5.50")
)

// newHandler is separate from main so that the tests can use it.
func newHandler(s *Store) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /tools", func(w http.ResponseWriter, r *http.Request) {
		tools, err := s.Tools(r.Context())
		reply(w, tools, err)
	})
	mux.HandleFunc("POST /tools", func(w http.ResponseWriter, r *http.Request) {
		name, fee := r.FormValue("name"), r.FormValue("fee")
		if !feePattern.MatchString(fee) {
			reply(w, nil, errFee)
			return
		}
		id, err := s.AddTool(r.Context(), name, fee)
		reply(w, map[string]int{"tool": id}, err)
	})
	mux.HandleFunc("POST /tools/{id}/lend", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id")) // 0 on nonsense, which no tool has
		loan, err := s.Lend(r.Context(), id, r.FormValue("borrower"))
		reply(w, map[string]int{"loan": loan}, err)
	})
	mux.HandleFunc("POST /loans/{id}/return", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		charge, err := s.Return(r.Context(), id)
		reply(w, map[string]string{"charge": charge}, err)
	})
	return mux
}

// reply sends v as JSON, or an error with a fitting status. Mistakes made by
// the caller are explained; anything else is logged and kept private.
func reply(w http.ResponseWriter, v any, err error) {
	status := http.StatusOK
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrOut), errors.Is(err, bytdb.ErrUniqueViolation):
		status = http.StatusConflict
	case errors.Is(err, errFee), errors.Is(err, bytdb.ErrCheck):
		status = http.StatusBadRequest
	default:
		log.Print(err)
		status, err = http.StatusInternalServerError, errors.New("something went wrong")
	}
	if err != nil {
		v = map[string]string{"error": err.Error()}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func main() {
	store, err := OpenStore("shed.db")
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: "127.0.0.1:8080", Handler: newHandler(store)}
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	log.Print("the shed is open on ", srv.Addr)

	// Stop in order: first the requests, then the database under them.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(grace)
	if err := store.Close(); err != nil {
		log.Fatal(err)
	}
}
```

## Trying it

Start it with `go run .`, and in another terminal:

```sh
curl -s 127.0.0.1:8080/tools -d name=Drill -d fee=5.50
curl -s 127.0.0.1:8080/tools -d name=Ladder -d fee=4
curl -s 127.0.0.1:8080/tools/1/lend -d borrower=Ada
curl -s 127.0.0.1:8080/tools/1/lend -d borrower=Ben
curl -s 127.0.0.1:8080/tools
curl -s -X POST 127.0.0.1:8080/loans/1/return
```

```text
{"tool":1}
{"tool":2}
{"loan":1}
{"error":"that tool is already out"}
[{"id":1,"name":"Drill","fee":"5.50","out":true},{"id":2,"name":"Ladder","fee":"4.00","out":false}]
{"charge":"5.50"}
```

And the mistakes:

```sh
curl -s 127.0.0.1:8080/tools -d name=Drill -d fee=6
curl -s 127.0.0.1:8080/tools -d name=Saw -d fee=cheap
curl -s 127.0.0.1:8080/tools/99/lend -d borrower=Ada
curl -s 127.0.0.1:8080/tools/2/lend -d borrower=
```

```text
{"error":"duplicate key value violates unique constraint \"tools_name_key\""}
{"error":"fee must be an amount such as 5.50"}
{"error":"not found"}
{"error":"new row for relation \"loans\" violates check constraint \"loans_borrower_check\""}
```

Stop the program with Ctrl-C and start it again. The tools are still there.

## Tests

With `:memory:`, each test gets a real database of its own. There is nothing to fake,
nothing to install and nothing to clean up. This is `shed_test.go`:

```go
package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.AddTool(t.Context(), "Drill", "5.50"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLendAndReturn(t *testing.T) {
	s, ctx := testStore(t), t.Context()

	loan, err := s.Lend(ctx, 1, "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lend(ctx, 1, "Ben"); !errors.Is(err, ErrOut) {
		t.Errorf("second loan: got %v, want ErrOut", err)
	}
	charge, err := s.Return(ctx, loan)
	if err != nil || charge != "5.50" {
		t.Errorf("charge = %q, %v; want 5.50 for the minimum of one day", charge, err)
	}
	if _, err := s.Lend(ctx, 1, "Ben"); err != nil {
		t.Errorf("after the return: %v", err)
	}
}

// Twenty people want the one drill at the same moment. Exactly one gets it.
func TestOnlyOneBorrower(t *testing.T) {
	s, ctx := testStore(t), t.Context()
	var wg sync.WaitGroup
	results := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := s.Lend(ctx, 1, "someone")
			results <- err
		})
	}
	wg.Wait()
	close(results)

	lent := 0
	for err := range results {
		if err == nil {
			lent++
		} else if !errors.Is(err, ErrOut) {
			t.Error(err)
		}
	}
	if lent != 1 {
		t.Errorf("the drill was lent %d times", lent)
	}
}

func TestStatusCodes(t *testing.T) {
	h := newHandler(testStore(t))
	for _, c := range []struct {
		path, form string
		want       int
	}{
		{"/tools", "name=Saw&fee=7", http.StatusOK},
		{"/tools", "name=Drill&fee=7", http.StatusConflict},
		{"/tools", "name=Axe&fee=-1", http.StatusBadRequest},
		{"/tools/99/lend", "borrower=Ada", http.StatusNotFound},
		{"/tools/1/lend", "borrower=", http.StatusBadRequest},
	} {
		r := httptest.NewRequest("POST", c.path, strings.NewReader(c.form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s %s: got %d, want %d", c.path, c.form, w.Code, c.want)
		}
	}
}
```

```sh
go test -race .
```

They pass, in well under a second. The second test is worth a look, because it checks
the promise that matters most here. It would catch you if you took the transaction out
of `Lend`.

## Where to go from here

Some ideas for making it your own:

- Add members, and refuse a loan to anyone who has a tool overdue. (Chapters 8 and 14)
- Add a page of statistics: the most popular tools, and income per month. (Chapters 11
  and 13)
- Add a `/backup` address that streams `BackupTo` to the caller. Protect it first.
  (Chapter 23)
- Open a door for psql next to the web server. (Chapter 22)

## The end of the road

You began with a file and one query, and you have finished with a program that keeps
its promises when twenty people ask at once. The appendices that follow are for
looking things up. For the finer points of each subject, see the
[reference documentation](../index.md).

Good luck with whatever you build.

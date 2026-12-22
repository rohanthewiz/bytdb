<!-- seed -->
# 22. Serving over the wire

So far, only one program could use the database. `bytdbd` turns it into a server.
It speaks the language of PostgreSQL, so most Postgres tools and drivers can talk to
it.

## Starting the server

Install it, and point it at a file:

```sh
go install github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd@latest
bytdbd -db shed.db
```

```sh run hidden
bytdbd -db shed.db -addr 127.0.0.1:5433 >server.log 2>&1 & echo $! > pid
wait_for psql "postgres://ada@127.0.0.1:5433/shed?sslmode=disable" -c 'select 1'
```

It listens on `127.0.0.1:5433`, which only programs on the same machine can reach.
Stop it with Ctrl-C.

## Connecting with psql

In another terminal, using the ordinary Postgres client:

```sh run
psql "postgres://ada@127.0.0.1:5433/shed?sslmode=disable" \
  -c "SELECT id, name, fee FROM tools WHERE category = 'garden'"
```

A server has one database, so the name at the end of the address can be anything.
For now the user name can be too.

psql's own commands work as well. `\dt` lists the tables (`-At` leaves out the frame):

```sh run
psql "postgres://ada@127.0.0.1:5433/shed?sslmode=disable" -At -c '\dt'
```

`\d loans` describes one table, with psql 17 or older. The query that psql 18 sends
for it uses a function that bytdb does not have yet.

## Connecting from Go

Any Postgres driver will do. This is pgx:

```go frag=none
ctx := context.Background()
conn, err := pgx.Connect(ctx, "postgres://ada@127.0.0.1:5433/shed?sslmode=disable")
check(err)
defer conn.Close(ctx)

var name string
var lent time.Time
check(conn.QueryRow(ctx, `
	SELECT m.name, l.lent FROM loans l JOIN members m ON m.id = l.member_id
	WHERE l.id = $1`, 9).Scan(&name, &lent))
fmt.Println(name, lent.Format(time.DateOnly))
```

The same goes for other languages: Python with psycopg, JavaScript with `pg`, Java
with JDBC. They think they are talking to Postgres. Where a tool depends on
something that bytdb lacks, such as `COPY`, it will not work. Appendix C has a list.

## One file, one process

While the server runs, it owns the file. Another program that tries to open it is
turned away:

```sh run
bytdb shed.db "SELECT 1"
```

That is what protects your data from two programs writing at once. Everyone should
go through the server instead.

```sh run hidden
stop_server pid
```

## A server inside your program

You can also have both: your program uses the engine directly, and opens a door for
others. It is handy for looking into a live program with psql.

```go frag=none
e, err := bytdb.Open("shed.db")
check(err)
defer e.Close()

srv := pgwire.NewServer(bsql.New(e))
go srv.ListenAndServe("127.0.0.1:5433")
defer srv.Shutdown(context.Background())
for range 100 { //hide
	if c, err := net.Dial("tcp", "127.0.0.1:5433"); err == nil { //hide
		c.Close() //hide
		break //hide
	} //hide
	time.Sleep(50 * time.Millisecond) //hide
} //hide

// The program carries on, at full speed, with e.
check(e.Insert("members", nil, "Femi", nil, "2026-05-20"))

// Somebody else sees the change at once.
conn, err := pgx.Connect(context.Background(), "postgres://ada@127.0.0.1:5433/shed?sslmode=disable")
check(err)
var n int
check(conn.QueryRow(context.Background(), `SELECT count(*) FROM members`).Scan(&n))
fmt.Println("members, seen from outside:", n)
conn.Close(context.Background())
```

`bsql` is bytdb's `sql` package, imported under another name, as in chapter 7.
`Shutdown` lets running statements finish. Call it before `e.Close()`, as the order
of the `defer`s does here.

The `pgwire` package is a module of its own, so add it with
`go get github.com/rohanthewiz/bytdb/pgwire`.

## Passwords

By default the server trusts everybody who can reach it. That is acceptable on your
own machine and nowhere else. To ask for passwords, make a file with one
`user:password` on each line:

```sh run
echo 'ada:correct-horse' > users.txt
chmod 600 users.txt
```

Name it when you start the server:

```sh
bytdbd -db shed.db -auth-file users.txt
```

```sh run hidden
bytdbd -db shed.db -addr 127.0.0.1:5433 -auth-file users.txt >server.log 2>&1 & echo $! > pid
wait_for psql "postgres://ada:correct-horse@127.0.0.1:5433/shed?sslmode=disable" -c 'select 1'
```

```sh run
psql "postgres://ada:wrong@127.0.0.1:5433/shed?sslmode=disable" -c "SELECT 1"
psql "postgres://ada:correct-horse@127.0.0.1:5433/shed?sslmode=disable" \
  -c "SELECT 'welcome' AS hello"
```

```sh run hidden
stop_server pid
```

Passwords are proved with SCRAM-SHA-256, as in Postgres, so the password itself
never crosses the network. Inside a program, use `srv.Auth`:

```go check=none
e, err := bytdb.Open("shed.db") //hide
check(err) //hide
srv := pgwire.NewServer(bsql.New(e)) //hide
srv.Auth = pgwire.NewCredentials()
srv.Auth.SetPassword("ada", os.Getenv("ADA_PASSWORD"))
```

There are no roles or permissions. Everyone who gets in can do everything.

## Encryption on the way

If clients connect over a network, encrypt the connection. Give the server a
certificate and refuse those who do not use it:

```sh
bytdbd -db shed.db -addr 0.0.0.0:5433 \
  -auth-file users.txt \
  -tls-cert server.crt -tls-key server.key -require-tls
```

`0.0.0.0` means "accept connections from other machines". Never use it without both
passwords and TLS. Clients then connect with `sslmode=verify-full`.

After renewing a certificate or editing the user file, send the server a `SIGHUP`,
and it reads both again without dropping anyone.

## Being a good client

The rules of chapter 16 matter more with a server, because now other people's
transactions can hold you up:

- A connection that sits idle inside a transaction is cut off after five minutes,
  so that it cannot block the other writers for ever.
- At most 100 clients can connect at once. Change it with `-max-conns`.
- `-concurrent-writes` turns on the mode of chapter 17. Clients then need retry
  loops for error `40001`.

Remember too that every query now makes a round trip. On one machine that costs
some tens of microseconds, against a few for a call inside your program. If only
one program needs the data, embedding is simpler and faster.

## Summary

- `bytdbd -db file` serves a database to Postgres clients.
- `pgwire.NewServer` does the same inside your program.
- By default there is no password, and only the local machine can connect.
- Beyond your own machine, use `-auth-file`, `-tls-cert` and `-require-tls`.

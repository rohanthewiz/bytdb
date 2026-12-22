<!-- Generated from book/src/23-keeping-data-safe.md, which is the file to edit; then: cd book && go test -update -->

# 23. Keeping data safe

This chapter is about bad days: power cuts, lost disks and stolen laptops.

## When is it saved?

By default, when bytdb says that a commit succeeded, the data is on the disk. Pull
the plug at that moment and it is still there. bytdb asks the disk to confirm, and
waits for the answer.

Waiting takes time, from a fraction of a millisecond to several, depending on the
disk. If you insert rows one by one, that wait is most of the cost. The first remedy
is to put many rows in one transaction, since the wait comes once per commit:

```go
db, err := sql.Open("bytdb", "shed.db") // the default: every commit is durable
check(err)
defer db.Close()
_, err = db.Exec(`CREATE TABLE readings (id int PRIMARY KEY, v int)`)
check(err)

one := time.Now()
for i := range 200 {
	_, err := db.Exec(`INSERT INTO readings VALUES ($1, $2)`, i, i)
	check(err)
}
separate := time.Since(one)

two := time.Now()
tx, err := db.Begin()
check(err)
for i := range 200 {
	_, err := tx.Exec(`INSERT INTO readings VALUES ($1, $2)`, 1000+i, i)
	check(err)
}
check(tx.Commit())
together := time.Since(two)

fmt.Println("one transaction was at least ten times faster:", separate > 10*together)
```

```text
one transaction was at least ten times faster: true
```

The second remedy is to give up part of the promise. With `sync=never`, bytdb hands
the data to the operating system and does not wait:

```go
db, err := sql.Open("bytdb", "shed.db?sync=never")
```

If your *program* crashes, nothing is lost. If the *machine* loses power, the last
few seconds of commits may be. The database will still open, and will still be
consistent, only a little older. That is a fair bargain for tests, caches and data
that you can fetch again. It is a poor one for orders and payments.

## Backups

A disk can fail, and a person can type `DELETE` without `WHERE`. You need copies.

```go
check(e.Backup("shed-backup.db"))
```

The copy is complete and consistent, and nobody has to stop working while it is
made. From the shell it is `.backup`:

```sh
bytdb shed.db ".backup nightly.db"
```

Do not copy the file with `cp` while a program is using it. You could catch it in
the middle of a write.

Restoring is simple, because a backup *is* a database. Open it, or put it in place
of the old file while no program is running:

```sh
bytdb -box shed-backup.db "SELECT count(*) AS loans FROM loans"
```

```text
┌───────┐
│ loans │
├───────┤
│    10 │
└───────┘
```

Try your restore once before you need it. And keep the copy on another machine:
`e.BackupTo(w)` writes to any `io.Writer`, such as an HTTP response or an upload.

Opening is also the test of a copy's health, because bytdb reads the whole file then
and checks every checksum on the way. A damaged copy is refused.

## Continuous copies

A nightly backup can lose a day's work. The `replicate` package loses only seconds.
It watches the log and ships each new piece to an object store such as Amazon S3:

```go
store, err := s3.New(s3.Config{
	Endpoint:  "https://s3.eu-west-1.amazonaws.com",
	Region:    "eu-west-1",
	Bucket:    "shed-backups",
	AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"),
	SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
})
check(err)

rep := replicate.New(e, store, replicate.Options{
	Prefix:   "shed",
	Interval: 5 * time.Second,
})
rep.Start()
defer rep.Close() // sends what is left; must come before e.Close()
```

```mermaid
flowchart LR
    P[your program] --> E[bytdb] --> F[("shed.db")]
    F -. "new pieces, every 5 s" .-> S[("object store")]
    S -. "after a disaster" .-> R["Restore: a new shed.db"]
```

The destination is an interface of four methods, `Put`, `Get`, `List` and `Delete`,
so you can write your own. For trying things out, a map will do:

```go
// mapStore keeps the "bucket" in memory. The mutex is there because the
// replicator works in the background.
type mapStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (s *mapStore) Put(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = bytes.Clone(data)
	return nil
}

func (s *mapStore) Get(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.m[key]
	if !ok {
		return nil, fmt.Errorf("no object %q", key)
	}
	return data, nil
}

// List must return the keys in order; Restore relies on it.
func (s *mapStore) List(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

func (s *mapStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
	return nil
}

ctx := context.Background()
store := &mapStore{m: map[string][]byte{}}

e, err := bytdb.Open("shed.db")
check(err)
rep := replicate.New(e, store, replicate.Options{Prefix: "shed"})
check(e.Insert("members", nil, "Femi", nil, "2026-05-20"))
check(rep.ShipNow(ctx)) // do not wait for the next interval
check(e.Close())

// The machine is lost. On a new one:
_, err = replicate.Restore(ctx, store, "shed", "restored.db")
check(err)
e2, err := bytdb.Open("restored.db")
check(err)
defer e2.Close()
n, err := e2.Count("members")
check(err)
fmt.Println("members after the disaster:", n)
```

```text
members after the disaster: 6
```

`bytdbd` can do all of this by itself. It takes the credentials from the usual
`AWS_…` environment variables. With `-restore-from`, a server that starts on an empty
machine first fetches the latest copy:

```sh
bytdbd -db shed.db -replicate-s3 s3://shed-backups/shed \
  -restore-from s3://shed-backups/shed
```

Two warnings. Replication copies mistakes as faithfully as everything else, so keep
ordinary backups as well. And it is a way to recover, not a second server that takes
over: the copy cannot be queried until you restore it.

## Encryption

Anyone who gets hold of the file can read it, unless it is encrypted. Give bytdb a
key of 32 random bytes when you create the database:

```sh
openssl rand -hex 32 > app.key
chmod 600 app.key
```

```go
db, err := sql.Open("bytdb", "secret.db?encryption_key_file=app.key")
check(err)
_, err = db.Exec(`CREATE TABLE notes (id serial PRIMARY KEY, body text)`)
check(err)
_, err = db.Exec(`INSERT INTO notes (body) VALUES ('the spare key is under the pot')`)
check(err)
check(db.Close())

file, err := os.ReadFile("secret.db")
check(err)
fmt.Println("readable in the file:", bytes.Contains(file, []byte("spare key")))

_, err = bytdb.Open("secret.db") // without the key
fmt.Println(err)
```

```text
readable in the file: false
btypedb: log file is encrypted but no encryption key was supplied
```

With the engine, pass `bytdb.WithEncryptionKey(key)`. For the server, use
`-encryption-key-file`.

You should know its limits:

- **Primary keys and indexed values are not encrypted.** Only the other columns
  are. Do not use something secret, such as an email address, as a key or in an
  index.
- **It protects the file, not the running program.** In memory the data is plain.
- **If you lose the key, you lose the data.** Nobody can recover it. Keep the key
  apart from the backups, and keep a copy of it.
- **It is decided at creation.** An existing plain file cannot be opened with a
  key. To convert it, copy the data into a new, encrypted database.

Backups and replicas of an encrypted database are encrypted with the same key.

## Summary

- Commits are durable by default. Group writes into transactions for speed.
- `Backup` copies a live database, and a backup is itself a database.
- `replicate` ships changes to an object store every few seconds.
- Encryption covers values but not keys. Guard the key.

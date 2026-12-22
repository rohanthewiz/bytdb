<!-- Generated from book/src/a1-sql-at-a-glance.md, which is the file to edit; then: cd book && go test -update -->

# Appendix A. SQL at a glance

One example of each form, for looking things up. The chapter in brackets has the
explanation.

## Tables

```sql
CREATE TABLE authors (                              -- [3]
    id    serial PRIMARY KEY,
    name  text NOT NULL,
    email citext UNIQUE
);
CREATE TABLE IF NOT EXISTS books (                  -- [8]
    id        serial PRIMARY KEY,
    author_id int NOT NULL REFERENCES authors (id) ON DELETE CASCADE,
    title     text NOT NULL,
    price     numeric(8,2) DEFAULT 0 CHECK (price >= 0),
    sold      date,
    UNIQUE (author_id, title)
);
CREATE INDEX books_price ON books (price DESC);     -- [18]

ALTER TABLE books ADD COLUMN pages int;             -- [19]
ALTER TABLE books ADD COLUMN lang text NOT NULL DEFAULT 'en';
ALTER TABLE books RENAME COLUMN pages TO length;
ALTER TABLE books ALTER COLUMN length TYPE bigint;
ALTER TABLE books ALTER COLUMN lang SET DEFAULT 'fr';
ALTER TABLE books ADD CONSTRAINT short CHECK (length < 5000);
ALTER TABLE books DROP CONSTRAINT short;
ALTER TABLE books DROP COLUMN length;
DROP INDEX books_price;
```

## Writing

```sql
INSERT INTO authors (name, email)                   -- [2]
VALUES ('Ursula', 'ursula@example.com'), ('Iain', 'iain@example.com');
INSERT INTO books (author_id, title, price)
VALUES (1, 'The Dispossessed', 9.99) RETURNING id;  -- [5]
INSERT INTO books (author_id, title, price)         -- [5]
VALUES (1, 'The Dispossessed', 8.99)
ON CONFLICT (author_id, title) DO UPDATE SET price = excluded.price;
INSERT INTO books (author_id, title)                -- from a query
SELECT id, 'Untitled' FROM authors;

UPDATE books SET price = price * 2, sold = NULL WHERE id = 1;
UPDATE books b SET title = a.name || ': ' || b.title
FROM authors a WHERE a.id = b.author_id AND b.title = 'Untitled';
DELETE FROM books WHERE id = 2 RETURNING title;
DELETE FROM books b USING authors a WHERE a.id = b.author_id AND a.name = 'Iain';
```

## Reading

```sql
SELECT DISTINCT lang FROM books;                    -- [4]
SELECT title, price FROM books
WHERE price BETWEEN 5 AND 20 AND title ILIKE '%the%' AND sold IS NULL
ORDER BY price DESC NULLS LAST, title
LIMIT 10 OFFSET 0;
SELECT a.name, count(b.id), sum(b.price)            -- [10, 11]
FROM authors a LEFT JOIN books b ON b.author_id = a.id
GROUP BY a.id HAVING count(b.id) < 100;
SELECT name FROM authors a                          -- [12]
WHERE EXISTS (SELECT 1 FROM books b WHERE b.author_id = a.id);
WITH dear AS (SELECT * FROM books WHERE price > 10)
SELECT count(*) FROM dear;
SELECT 1 UNION ALL SELECT 2;
SELECT title, rank() OVER (PARTITION BY author_id ORDER BY price DESC)
FROM books;                                         -- [13]
SELECT CASE WHEN price > 10 THEN 'dear' ELSE 'cheap' END,
       coalesce(sold, current_date), price::int
FROM books;
```

## Views, sequences, transactions

```sql
CREATE VIEW unsold AS SELECT * FROM books WHERE sold IS NULL;   -- [12]
CREATE SEQUENCE tickets START 100;                              -- [9]
SELECT nextval('tickets'), currval('tickets');

BEGIN;                                                          -- [16]
SAVEPOINT a;
DELETE FROM books;
ROLLBACK TO a;
COMMIT;

EXPLAIN SELECT * FROM books WHERE id = 1;                       -- [18]
TRUNCATE books RESTART IDENTITY;                                -- [5]
VACUUM;                                                         -- [24]
DROP VIEW unsold;
DROP TABLE authors CASCADE;
```

## Types

| Type | Holds | In Go, by `database/sql` |
|---|---|---|
| `smallint`, `int`, `bigint` | whole numbers | `int64` |
| `serial` | a whole number that fills itself in | `int64` |
| `numeric(p,s)` | exact decimals | `string` |
| `double precision` | approximate numbers | `float64` |
| `text`, `varchar(n)`, `citext` | text | `string` |
| `bool` | true or false | `bool` |
| `date`, `timestamp`, `timestamptz` | days and moments | `time.Time` |
| `interval` | a length of time | `string` |
| `uuid`, `jsonb`, `text[]`, `money`, `bit(n)` | see chapters 3 and 15 | `string` |
| `bytea` | raw bytes | `[]byte` |

The [features page](../features.md) lists every function and every variation.

-- The tool shed: the sample database used throughout the bytdb book.
-- Load it into a new file with:  bytdb shed.db < toolshed.sql

CREATE TABLE members (
    id     serial PRIMARY KEY,
    name   text NOT NULL,
    email  text UNIQUE,
    joined date NOT NULL
);

CREATE TABLE tools (
    id       serial PRIMARY KEY,
    name     text NOT NULL,
    category text NOT NULL,
    fee      numeric(6,2) NOT NULL CHECK (fee >= 0)   -- per day
);

CREATE TABLE loans (
    id        serial PRIMARY KEY,
    tool_id   int  NOT NULL REFERENCES tools,
    member_id int  NOT NULL REFERENCES members,
    lent      date NOT NULL,
    returned  date                                    -- NULL while it is out
);

INSERT INTO members (name, email, joined) VALUES
    ('Ada',   'ada@example.com',   '2025-09-01'),
    ('Ben',   'ben@example.com',   '2025-11-15'),
    ('Chloe', 'chloe@example.com', '2026-01-10'),
    ('Dev',   NULL,                '2026-02-20'),
    ('Esi',   'esi@example.com',   '2026-04-02');

INSERT INTO tools (name, category, fee) VALUES
    ('Hammer',        'hand',   1.00),
    ('Spirit level',  'hand',   1.50),
    ('Drill',         'power',  5.50),
    ('Circular saw',  'power',  7.25),
    ('Tile cutter',   'power',  8.00),
    ('Wheelbarrow',   'garden', 3.00),
    ('Hedge trimmer', 'garden', 6.00),
    ('Ladder',        'access', 4.00);

INSERT INTO loans (tool_id, member_id, lent, returned) VALUES
    (3, 1, '2026-03-02', '2026-03-04'),
    (8, 2, '2026-03-05', '2026-03-06'),
    (1, 1, '2026-03-10', '2026-03-17'),
    (3, 3, '2026-03-14', '2026-03-15'),
    (6, 2, '2026-04-01', '2026-04-05'),
    (7, 4, '2026-04-11', '2026-04-12'),
    (3, 2, '2026-04-18', '2026-04-21'),
    (8, 1, '2026-05-02', '2026-05-03'),
    (4, 3, '2026-05-09', NULL),
    (3, 4, '2026-05-12', NULL);

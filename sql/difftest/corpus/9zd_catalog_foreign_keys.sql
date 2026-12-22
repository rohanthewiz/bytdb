-- What psql reads to list foreign keys in \d (N-180): the trigger flags
-- of the tables, pg_constraint's inheritance columns and
-- pg_partition_ancestors.

-- @setup
create table p (id int primary key, u int unique);
create table k (id int primary key, pid int references p(id), constraint k_pos check (id > 0));
create table lone (id int primary key);

-- @queries
-- @ordered
select relname::text, relhastriggers from pg_class where relname in ('p', 'k', 'lone') order by 1;
-- @ordered
select tablename::text, hastriggers from pg_tables where tablename in ('p', 'k', 'lone') order by 1;
-- @ordered
select conname::text, contype::text, conislocal, coninhcount::int = 0, connoinherit from pg_constraint
  where conrelid in ('p'::regclass, 'k'::regclass) order by 1;
select a.relid::text from pg_partition_ancestors('p') a;
select pg_partition_ancestors('k')::text;
select count(*) from pg_partition_ancestors(null);
select count(*) from pg_partition_ancestors(12345);

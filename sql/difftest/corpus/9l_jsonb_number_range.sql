-- jsonb numbers within numeric's range (N-100): jsonb_in reads each
-- number through numeric_in, so a number with more than 131072 integer
-- digits, a scale as written past 16383, or an exponent past INT_MAX/2
-- is "value overflows numeric format" (22003). A zero has no integer
-- digits, so any smaller exponent leaves it 0.

-- @setup
create table jnr (id int primary key, j jsonb);

-- @queries
select '1e131071'::jsonb = '1e131071'::jsonb;
select '9.99e131071'::jsonb is not null, '0.1e131072'::jsonb is not null;
select '[1e-16383, 123e-16381]'::jsonb is not null;
select '[1e2, 0e131073, 1.50, 0.000e500000, 0e1073741823]'::jsonb;
select '[0e-3, -0e5, 0.0e2000, -0.00e+3]'::jsonb;
select '[0e131073]'::jsonb ->> 0;
select jsonb_typeof('1e131071'::jsonb), jsonb_typeof('1e400'::jsonb);
select jsonb_array_length('[1e400, 2]'::jsonb);
select '0e131073'::numeric, '0.000e500000'::numeric;
-- @error 22003
select '1e131072'::jsonb;
-- @error 22003
select '10e131071'::jsonb;
-- @error 22003
select '{"a": [1, {"b": 1e-16384}]}'::jsonb;
-- @error 22003
select '[1.0e-16383]'::jsonb;
-- @error 22003
select '100e-16385'::jsonb;
-- @error 22003
select '0e-16384'::jsonb;
-- @error 22003
select '0e1073741824'::jsonb;
-- @error 22003
select '1e99999999999'::jsonb;
-- @error 22003
insert into jnr values (1, '{"x": -1e131072}');
-- @error 22003
select '0e1073741824'::numeric;

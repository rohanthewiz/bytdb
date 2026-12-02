#!/bin/sh
# gen.sh: regenerate golden.tsv from a Postgres 17 server.
#
#   PGURL=postgres://postgres:pg@localhost:55433/postgres ./gen.sh
#
# Needs psql. The goldens were captured from postgres:17.11 (docker,
# arm64); without a local psql, the same capture is
#
#   docker exec -i <container> psql -U postgres -X -q -A -t -F "$(printf '\t')" \
#     -v ON_ERROR_STOP=1 < gen.sql > golden.tsv
#
# bytdb targeted Postgres 16 (16.9) until N-069 moved it to 17.
set -e
cd "$(dirname "$0")"
psql "${PGURL:?set PGURL}" -X -q -A -t -F '	' -v ON_ERROR_STOP=1 -f gen.sql > golden.tsv
wc -l golden.tsv

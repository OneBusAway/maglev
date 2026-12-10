---
paths:
  - "gtfsdb/**"
---

# Database layer (`gtfsdb/`)

- Write queries in `gtfsdb/query.sql` and run `make models`. Do not edit
  `db.go`, `models.go` or `query.sql.go` by hand. sqlc generates them.
- SQL is written by hand only where sqlc does not support it: FTS5 search
  (`fts_queries.go`), the R-tree stop index (`stops_rtree.go`), and multi-row
  inserts during import (`batch_insert.go`). Do not write SQL by hand for a
  query that sqlc supports.
- When you change `schema.sql`, increase `schemaVersion` in `helpers.go`.
  Then add an entry for the new version, with the SHA-256 hash of the new
  `schema.sql`, to the `knownHashes` map in
  `TestSchemaVersion_MatchesSchemaHash` (`helpers_test.go`). Do not change the
  existing entries.

---
paths:
  - "gtfsdb/**"
---

# Database layer (`gtfsdb/`)

- Write queries in `gtfsdb/query.sql` and run `make models`. Do not edit
  `db.go`, `models.go` or `query.sql.go` by hand. sqlc generates them.
- `fts_queries.go` (FTS5 search) and `stops_rtree.go` (R-tree stop index)
  contain hand-written SQL because sqlc does not support that syntax. They
  are documented exceptions. Do not add other hand-written queries.
- When you change `schema.sql`, increase `schemaVersion` in `helpers.go`, and
  add the hash of the new `schema.sql` for the new version to `knownHashes`
  in `helpers_test.go`. Do not change the entries for earlier versions.

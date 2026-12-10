---
paths:
  - "gtfsdb/**"
---

# Database layer (`gtfsdb/`)

- All queries are sqlc queries in `gtfsdb/query.sql`. After you change it or
  `schema.sql`, run `make models`. Do not edit `db.go`, `models.go` or
  `query.sql.go` by hand. sqlc generates them.
- Two query files are written by hand, because sqlc does not support their
  syntax: `fts_queries.go` (FTS5) and `stops_rtree.go` (R-tree). Do not add
  more. If sqlc supports a query, put it in `query.sql`.
- When you change `schema.sql`, also increase `schemaVersion` in `helpers.go`.
  Then add the new SHA-256 hash to the end of `knownHashes` in
  `TestSchemaVersion_MatchesSchemaHash` (`helpers_test.go`). Keep the existing
  entries. `.gitattributes` sets LF line endings for `schema.sql`, so the hash
  is the same on Windows.
- Times in `stop_times` are nanoseconds from the start of the service day. See
  "Times" in `CLAUDE.md`.

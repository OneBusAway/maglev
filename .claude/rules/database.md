---
paths:
  - "gtfsdb/**"
---

# Database layer (`gtfsdb/`)

- All queries are sqlc queries in `gtfsdb/query.sql`. After changing it or
  `schema.sql`, run `make models`. Never hand-edit `db.go`, `models.go` or
  `query.sql.go`: they are generated.
- Only two query files are written by hand, because sqlc can't express them:
  `fts_queries.go` (FTS5) and `stops_rtree.go` (R-tree). Don't add more; if
  sqlc can express a query, it belongs in `query.sql`.
- When you change `schema.sql`, also bump `schemaVersion` in `helpers.go` and
  append, without overwriting earlier entries, the new SHA-256 to `knownHashes`
  in `TestSchemaVersion_MatchesSchemaHash` (`helpers_test.go`).
  `.gitattributes` forces LF on `schema.sql` so the hash matches on Windows.
- Times in `stop_times` are nanoseconds from the start of the service day. See
  "Times" in `CLAUDE.md`.

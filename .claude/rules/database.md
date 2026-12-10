---
paths:
  - "gtfsdb/**"
---

# Database layer (`gtfsdb/`)

- Do not edit `db.go`, `models.go` or `query.sql.go` by hand. sqlc generates
  them from `query.sql`, so add or change sqlc queries in `query.sql` and run
  `make models`.
- You can also write SQL by hand in any file that is not generated.
- When you change `schema.sql`, increase `schemaVersion` in `helpers.go`, and
  add the hash of the new `schema.sql` for the new version to `knownHashes`
  in `helpers_test.go`. Do not change the entries for earlier versions.

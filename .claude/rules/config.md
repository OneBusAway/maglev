---
paths:
  - "internal/appconf/**"
  - "cmd/api/**"
  - "config*.json"
---

# Configuration

`README.markdown` documents every option and default. Behavior a reader of the
README wouldn't expect:

- `JSONConfig.normalizeStaticFeeds` folds the legacy `gtfs-static-feed` object
  into `GtfsStaticFeeds` and fills in IDs. Read `GtfsStaticFeeds` only:
  `GtfsStaticFeed` is set only by JSON decoding.
- Only the first static feed is imported. `default-agency-id` and
  `agency-id-mappings` are validated but not applied, and `headers` is
  accepted but not sent. `ToGtfsConfigData` logs a warning when they are set.
- `GTFS_STATIC_AUTH_NAME`/`GTFS_STATIC_AUTH_VALUE` apply only with exactly one
  static feed. With more feeds, or in manifest mode, they are a startup error,
  so a secret is never silently dropped.
- Manifest mode (`gtfs-bundle-inputs-url`): `resolveBundleInputs` in
  `cmd/api` fetches the manifest once, at startup, through
  `internal/bundleinputs`. Failure stops startup. The periodic static reload
  doesn't re-read it yet.
- Keep `config.schema.json` in step when you add or change an option.

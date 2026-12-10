---
paths:
  - "internal/appconf/**"
  - "cmd/api/**"
  - "config*.json"
---

# Configuration

`README.markdown` documents every option and its default. This file lists
behavior that the README does not describe.

- `JSONConfig.normalizeStaticFeeds` moves the old `gtfs-static-feed` object
  into `GtfsStaticFeeds` and sets missing feed IDs. Read only
  `GtfsStaticFeeds`. Only JSON decoding sets `GtfsStaticFeed`.
- Maglev imports only the first static feed. It validates `default-agency-id`
  and `agency-id-mappings` but does not apply them. It accepts `headers` but
  does not send them. `ToGtfsConfigData` logs a warning when these are set.
- `GTFS_STATIC_AUTH_NAME` and `GTFS_STATIC_AUTH_VALUE` apply only when exactly
  one static feed is configured. With more feeds, or in manifest mode, they
  stop startup with an error. This way a credential is never ignored without
  an error.
- Manifest mode (`gtfs-bundle-inputs-url`): `resolveBundleInputs` in `cmd/api`
  fetches the manifest once at startup through `internal/bundleinputs`. If the
  fetch fails, startup stops. The periodic static reload does not fetch the
  manifest again yet.
- When you add or change an option, update `config.schema.json` too.

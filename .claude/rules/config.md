---
paths:
  - "internal/appconf/**"
  - "cmd/api/**"
  - "config*.json"
---

# Configuration

- When you add or change an option, update `config.schema.json` and the
  options tables in `README.markdown`. No test checks either of them.
- Code reads static feeds only from `GtfsStaticFeeds`. The legacy
  `gtfs-static-feed` key is converted into that list when the config loads.
- If Maglev accepts an option but does not apply it yet, log a warning at
  startup when the option is set.
- Never ignore a configured credential without an error. If a credential
  cannot be applied, for example because it does not say which feed it is
  for, stop startup with an error that says why.

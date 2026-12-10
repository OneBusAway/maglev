---
paths:
  - "**/*.go"
---

# Go code

## Code reuse

- Before you write a parser, a validator, a reference builder, or a status or
  distance calculation, search for an existing helper. Reviewers comment on
  this more often than on anything else.
- Put parsing functions in `internal/utils/api.go` and validation functions
  in `internal/utils/validation.go`.
- Put code that other packages or handlers can use in a shared file for its
  category, not in a handler file.

## Tests

- Every new branch or condition needs a test.
- A bug fix needs a test that fails without the fix and passes with it.

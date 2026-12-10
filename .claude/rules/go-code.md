---
paths:
  - "**/*.go"
---

# Go code

Reviewers check every rule below.

## Readability

- Put each separate task in a function with a clear name. A reader should
  understand a handler from the sequence of functions it calls.
- Keep each function at one level of detail: a function either coordinates
  other functions or does one low-level task, not both.
- Choose names that say what a value is for. Short names such as `d`, `tmp`
  or `val2` are acceptable only for values with a small scope, such as loop
  indexes, receivers, `err` and `ctx`.
- Write comments that explain why, not what. Add a comment for a constraint,
  workaround or invariant that the code does not make clear. Every exported
  function, type and package needs a doc comment that starts with its name.
- Return early instead of nesting `if`/`else` blocks.
- Split long boolean expressions across lines, or assign them to a named
  variable, such as `isEligibleForRealtime := ...`.
- Declare each variable close to where you use it.
- Use named constants instead of unexplained numbers and strings.
- Avoid several arguments of the same type in a row, especially booleans, as
  in `buildStopResponse(stop, true, false)`. Use a struct with named fields,
  or, for a single call, assign the values to named variables just before the
  call.
- Keep cognitive complexity low. SonarCloud reports it on each PR. Use one
  shared type for each concept instead of several types that describe the
  same thing.

## Code reuse

- Before you write a parser, a validator, a reference builder, or a status or
  distance calculation, search for an existing helper. Reviewers comment on
  this more often than on anything else.
- Put parsing functions in `internal/utils/api.go` and validation functions
  in `internal/utils/validation.go`.
- Put code that other packages or handlers can use in a shared file for its
  category, not in a handler file.
- Do not use a helper that does not fit the case. A helper used for the wrong
  purpose makes the code harder to review.

## Tests

- Every new branch or condition needs a test. Remove code that nothing uses.
- Follow the existing test conventions. Do not add tests only to raise
  coverage.
- A bug fix needs a test that fails without the fix and passes with it.

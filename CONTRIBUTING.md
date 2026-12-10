# Contributing to Maglev

This guide applies to everyone who changes Maglev, including people who use
coding agents. Follow it while you write code, not only before you open a PR.
Reviewers check every rule in it. For setup and commands, see
`README.markdown`.

## Before You Start

Every PR must link to an issue that a maintainer has triaged. A maintainer has
triaged an issue if they labeled it, commented to confirm the problem, or
assigned it to you. If no such issue exists, open one. Then wait for a
maintainer to confirm the problem and the approach before you write code. A PR
without a triaged issue is converted back to Draft. Small fixes, such as typos
or broken links, do not need an issue.

## Pull Requests

### Template

A bot checks each PR description against `.github/pull_request_template.md`.
If something is missing, the bot adds a comment that lists it, and the "PR
template" check fails until you fix it. When the check passes, the PR gets the
`follows-template` label. For a typo or broken-link fix, a maintainer adds the
`skip-template-check` label.

### Size and Scope

- Keep each PR compact and focused on one issue. A reviewer should be able to
  understand the whole change without switching between PRs.
- Open one PR per issue. If a PR addresses more than one issue, split it.
- Do not split one change into a chain of dependent PRs only to make each PR
  smaller. A stack of PRs that only make sense together is as hard to review
  as one large PR. Keep the change in one PR, and use commits to separate its
  steps.
- Leave out changes that the issue does not need. Related fixes and cleanup
  are fine, in separate commits.

### Commits

Each commit contains one logical change. Its message says what changed and
why.

- Subject line: at most 50 characters, starts with a capital letter, uses the
  imperative mood ("Add", not "Added"), and has no period at the end.
- Leave a blank line after the subject. Then write a body, wrapped at 72
  characters, that explains what changed and why.
- A message must make sense without the PR. Do not write "apply review
  comments" or "address PR feedback". Write the reason for the change.
- Do not credit a coding agent in commits. For example, do not add a
  `Co-Authored-By` line for Claude or a similar tool. The person who submits
  the code is its author and is responsible for it.

### Before Committing

Run the checks that apply to your change, and fix any failures:

| If you changed | Run |
| --- | --- |
| Behavior, dependencies, SQL, tests or test data | `make test` (CGO) or `make test-pure` (no C compiler) |
| Go code | `CGO_ENABLED=1 go vet -tags "sqlite_fts5 sqlite_math_functions" ./...` and `CGO_ENABLED=0 go vet -tags purego ./...`. Run `gofmt` on the changed files |
| `gtfsdb/query.sql` or `gtfsdb/schema.sql` | `make models`, then the tests |
| Only documentation, comments, GitHub metadata or CI | Unit tests are not needed. Run the checks that apply, such as workflow validation. If you change a build or test workflow, check that the workflow still runs |

Decide by what the change affects, not by the file type. If you skip unrelated
tests, you must still run the build, lint and code-generation checks that your
change affects. Read your diff before you commit. In the PR, list the checks
you ran, the checks you skipped and why, and the checks you could not run.

### Review Feedback

- Make requested changes in new commits. Do not rebase or force-push after
  review has started, because the reviewer then has to review the whole PR
  again.
- Finish the PRs that are in review before you start new ones.

## API Behavior and Scope

- **Scope.** Only the endpoints listed on the
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope)
  page are in scope. Do not implement or fix any other endpoint, even if
  Maglev still serves it. For example, `block` is out of scope.
- **Spec.** Each endpoint's page on the
  [maglev.wiki](https://github.com/OneBusAway/maglev/wiki) defines its
  parameters, defaults, response fields and status codes. The page describes
  how the Java OneBusAway server behaves. Maglev behaves the same way, except
  where the page's Implementation Decisions section records a deliberate
  difference. If an in-scope endpoint has no wiki page yet, follow the Java
  implementation and say so in the PR description.
- **OpenAPI.** `testdata/openapi.yml` is a copy of the file in
  [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml).
  Do not edit it by hand. CI fails when the copy is out of date; run
  `make update-openapi` to update it. The file is used to generate the client SDKs, and it has known errors.
  For example, it gives trips-for-route's `includeStatus` and
  `includeSchedule` a default of `false`, but Java and the wiki use `true`.
  When openapi.yml and the wiki differ, follow the wiki and open an issue on
  sdk-config. An endpoint that is not in the SDK, such as
  `/api/where/metrics.json`, does not need an openapi.yml entry, but the PR
  description must say why.
- **Differences between handlers.** If your handler behaves differently from
  other handlers, say so in the PR description. Examples are a different
  response envelope or a different meaning for a common parameter. Such
  differences often come from gaps in the spec. The reviewer decides how to
  resolve them and updates the wiki. Your PR does not have to wait for that.
- **Comparison with Java.** If your PR changes the response of an endpoint
  that the Java server also serves, add to the PR description the Java
  production server's response to the same request. Put it next to Maglev's
  response before and after your change. If Maglev differs from Java on
  purpose because Java is wrong, explain why. The legacy API documentation is
  at https://developer.onebusaway.org/api/where/methods.

## Writing Code

The rules for writing code are in `.claude/rules/`. Each file covers one
topic or one part of the code:

| File | Covers |
| --- | --- |
| `go-code.md` | Readability and test coverage for all Go code |
| `code-reuse.md` | Where shared helpers are, and where to put new ones |
| `restapi.md` | Handlers, routes, responses and errors |
| `gtfs-manager.md` | Locks and real-time data in `internal/gtfs` |
| `database.md` | sqlc, hand-written SQL and schema changes |
| `testing.md` | Test helpers and test data |
| `config.md` | Configuration behavior that the README does not describe |

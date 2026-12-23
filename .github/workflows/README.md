# What CI runs, and when

| Check | Pull request | Push to `dev`, `master`, `vX.Y-dev` | Daily, on `dev` |
| --- | --- | --- | --- |
| Build, `go vet`, mocks | Go changes | always | |
| Lint, for new findings | Go changes | the last push's changes | |
| Generated Protobuf code | Protobuf or `go.mod` changes | always | |
| Unit tests with the race detector | Go changes; unaffected packages come from the cache | always, from the cache | all, without the cache |
| End-to-end `dashcore` | changes to the node or the networks | | yes |
| End-to-end `rotate` | changes to CI or to that network | always | yes |
| End-to-end `blocksync-slow-apply`, `consensus-v3-*` | changes to that network | | yes |
| `abci-cli` and kvstore app scripts | | | yes |
| `govulncheck` | dependency changes | | yes |
| Markdown links | relative links in changed files | | every link |
| Super-linter (YAML, OpenAPI) | | | yes |

[`ci.yml`](ci.yml) holds the first two tiers and [`daily.yml`](daily.yml) the
third. [`scripts/ci-plan.sh`](../../scripts/ci-plan.sh) decides what a change
can affect. A file it does not recognise runs the Go checks.

Jobs that compile and lint run on the organisation's `dash-x64-build` pool while
it has room, and on GitHub-hosted runners otherwise;
[`select-runner.yml`](select-runner.yml) decides. Unit tests and end-to-end
networks always run on GitHub-hosted runners, because many of them depend on
timing.

## Choosing a tier

A check belongs on pull requests if it finds problems that a change introduces
and nothing cheaper there finds. It belongs in the daily run if it can start
failing without a commit, such as advisories and external links, or if it rarely
finds anything.

## The test cache

Go stores the result of each package's tests and reuses it while the package, its
dependencies, the files and environment variables its tests read, and the build
flags stay the same. Pushes save that cache and pull requests restore it from
their base branch, so a pull request runs the tests its change can affect. A
missing or outdated cache only means that more tests run. So does a fresh
checkout for the few packages whose tests read files in the repository, because
Go compares those by modification time.

Failures are never cached, so a flaky test that fails runs again next time. The
daily run ignores cached results.

## Branch protection

Require `CI gate`, and no other job of `ci.yml`. It fails if a job it waits for
fails, and accepts the ones that did not apply. Events that need no run, such as
a title edit, report under another name, because GitHub counts a skipped job as
a passed check. So do pull requests stacked on another branch: when one moves to
a release line, it must not keep the result it got against its old base.

## Daily failures

A failed daily run opens an issue, or comments on the open one. The next run in
which everything ran and passed closes it. Days without commits only check
advisories and links.

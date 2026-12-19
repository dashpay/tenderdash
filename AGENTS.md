# AGENTS

This file defines the minimum rules for AI agents working on Tenderdash.
It does not duplicate details from the style guide; instead, it references the source.

## Code Conventions and Style (Go, tests, comments)

Follow the rules in `STYLE_GUIDE.md`. Do not duplicate them here or in other
agent configuration files.

## Code quality and security

1. Ensure all changed code passes the linter.
2. Ensure the code is thread-safe. Check memory leaks, deadlocks and race conditions.
3. Review implementation to find any security issues. Identify and verify edge cases. Check known security issues.
4. If unsure, explicitly report any potential security issues, gaps, missing features and TODO items.


## Repo Structure and Key Directories

Key directories:

- `abci/` – Application BlockChain Interface (app ↔ consensus boundary)
- `cmd/` – CLI/binary entrypoints
- `config/` – configuration structs, defaults, and config tests
- `crypto/` – cryptographic primitives and key handling
- `dash/` – Dash-specific components (quorums, validators, etc.)
- `docs/` – documentation
- `internal/` – internal (unexported) packages
- `libs/` – shared utility libraries
- `node/` – node setup, lifecycle, and reactor wiring
- `proto/` – protobuf definitions (source of truth for wire types)
- `rpc/` – JSON-RPC server and client
- `spec/` – protocol specification
- `types/` – domain types (Block, Vote, Commit, etc.)
- `test/` – integration tests and test support
- `tools/`, `scripts/` – helper tools and automation scripts

**Do not edit generated files** (e.g. `*.pb.go`). Edit the `.proto` source
and regenerate with `make proto-gen`.

## Building, Testing, and Linting

```bash
# Build the BLS native library (dash-pkc, from the base-sdk submodule) into
# third_party/dash-pkc: needs Python 3, bazelisk, rustup, a C compiler
# and llvm-ar.
# Once per checkout or worktree.
make build-bls

# Build (includes build-bls)
make build

# Run all unit tests (-p 1, -tags deadlock)
make test

# Run all unit tests with race detector (-p 1)
make test_race

# Lint lines changed vs origin/dev (what CI enforces);
# stacked PRs: make lint LINT_BASE=origin/<base-branch>
make lint

# Format
make format
```

### Running targeted tests

Most packages link BLS through cgo. The bindings
(`github.com/dashpay/base-sdk/pkgs/pkc/ffi/go/pkgs/bls12`) find the library
through pkg-config. The Makefile points `PKG_CONFIG_PATH` at the prefix
`make build-bls` installs; for a bare `go test`, `go vet` or `go build`,
export it once per shell:

```bash
export CGO_ENABLED=1
export PKG_CONFIG_PATH="$(git rev-parse --show-toplevel)/third_party/dash-pkc/lib/pkgconfig"

go test -race -count=1 -run 'TestName' ./internal/p2p/
```

- Without it, cgo fails with `Package dash-pkc was not found in the
  pkg-config search path`.
- `third_party/dash-pkc/` exists only where `make build-bls` ran. In a fresh
  clone or a new `git worktree`, run it there, or point `PKG_CONFIG_PATH` at
  another checkout's prefix built from the same base-sdk revision.
- `go.mod` pins the bindings by a pseudo-version of base-sdk; the
  `third_party/base-sdk` submodule must be at the same commit, which
  `make build-bls` checks. Bump both together.
- CI (`.github/workflows/tests.yml`) builds and caches the prefix through
  `.github/actions/bls` and runs `go test -race -timeout=5m` over package
  groups (`make test-group-N NUM_SPLIT=6`).
- `cmd/abcidump` needs `libpcap-dev`.
- `-count=1` bypasses the Go test cache when re-running unchanged tests.

## Working with Dependencies and Tools (Go modules, Buf, etc.)

- Go dependencies are managed via Go Modules. Only update required modules.
- To review newer versions: `go list -u -m all`.
- If build issues arise, use `go mod tidy`.
- Protobufs: `buf` and `gogoproto` are required.
  - Lint: `make proto-lint`
  - Breaking changes: `make proto-check-breaking`
  - Generation: `make proto-gen`
  - Formatting: `make proto-format` (requires `clang-format`)

## Branching and PR Workflow

- `dev` is the integration branch; `master` is the latest stable Dash Platform release line.
- Create feature branches from `origin/dev` and open PRs into `dev` by default.
  Stable hotfixes branch from `master` and are forward-ported to `dev`.
- Use a `vX.Y-dev` base only for release work when maintainers explicitly
  designate that branch. Never select one just because it exists on the remote.
- Keep commits focused and well-described.
- Use conventional commit format for commit and PR titles.
- Do not manually edit or generate `CHANGELOG.md` for development changes.
  The project release skill prepares it only for a requested release.
- PR descriptions: read `.github/PULL_REQUEST_TEMPLATE.md`, fill in every
  section, base content on the full diff against the target branch.
- AI code review (`.github/workflows/claude-code-review.yml`) is opt-in:
  maintainers trigger it via the `claudius-review` label.
  See `CONTRIBUTING.md` for the review process.


## Security and Privacy (secrets, keys, logs)

- Private keys and configuration files containing keys are secret: do not log
  them or commit them to the repo.
- Particularly sensitive files: `config/priv_validator_key.json`,
  `config/node_key.json`, TLS keys (`tls-key-file` in config).

## Common Pitfalls

- BLS native dependency must be built before Go binaries (`make build` handles
  this); standalone `go` commands need `PKG_CONFIG_PATH` from
  [Running targeted tests](#running-targeted-tests).
- `*.pb.go` files are generated — never edit them by hand.
- `gogoproto` extensions (e.g., `nullable`, `customtype`) can produce
  unexpected Go types; always check the generated code after proto changes.
- Some packages under `internal/` import `dash/` types; be mindful of import
  cycles when moving code between packages.

## Dash Platform releases

Tenderdash is supported as a component of Dash Platform development, not as an
independent consensus product with a fixed minor-version support window.
Use [tenderdash-release](.agents/skills/tenderdash-release/SKILL.md) for release
analysis or a requested release. Read the actual history and diffs before
selecting SemVer; a normal development task does not authorize publication.
See [RELEASES.md](RELEASES.md) for release preparation and coordinated rollout.

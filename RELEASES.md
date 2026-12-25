# Dash Platform component releases

Tenderdash releases are coordinated with Dash Platform development and deployed
networks. A version number is not permission to roll out a consensus change
independently. Support is defined by Platform needs, not by a fixed count of
Tenderdash minor versions; see [README.md](README.md) and [SECURITY.md](SECURITY.md).

## Project release skill

Use [$tenderdash-release](.agents/skills/tenderdash-release/SKILL.md) to analyze
or prepare a release. Codex discovers it under `.agents/skills/`. Claude Code
uses `/tenderdash-release` through the `.claude/skills/tenderdash-release` symlink
to the same canonical `SKILL.md`. It reviews actual commits and net diffs,
selects the baseline and SemVer with a compatibility rationale, and prepares
reviewable release metadata. Analysis alone never creates a tag or release.

The skill replaces the branch-inference release script and the legacy manual
GoReleaser workflow. The local helpers collect evidence and build signed Linux
amd64/arm64 archives. Publication requires an explicit Docker workflow dispatch
and release approval. No image or tag is published by the planning helpers.

## Branches and release sources

| Branch/source | Purpose |
| --- | --- |
| `dev` | Integration for the next coordinated Platform release |
| `vX.Y-dev` | Optional integration branch explicitly designated by maintainers for a release |
| `master` | Latest stable release line |
| Temporary feature/release/hotfix branch | Isolated work, release freeze, or stable fix |
| Previously released tag | Exceptional fix for another affected Platform deployment |

Next releases start from a reviewed integration commit on `dev` by default.
When maintainers designate a release branch, fetch it and pass its name to
`scripts/release/plan.py --mode next` (for example `--release-branch v2.1-dev`).
Target that branch for preparation and prerelease PRs. Review changes from
the latest published stable tag reachable from the frozen candidate and
promote the reviewed release to `master`. Keep unrelated `dev` changes out.

Current-stable hotfixes start from master, excluding unreleased development work.
Forward-port stable fixes to integration. Keep next-version development out of
a patch release.
A fix for another deployed line starts from its exact released tag and requires
an explicit Platform support decision rather than automatic maintenance promises.

Release tags remain `vX.Y.Z`; prereleases use `vX.Y.Z-dev.N`. The skill evaluates
SemVer from compatibility, not branch names or `feat`/`fix` labels.

A pull request merged into `dev` is assigned to the next release's milestone
(`.github/workflows/milestone.yml`): the open `vX.Y` milestone with the lowest
version above the latest stable release, so with `v1.8.2` released it lands in
`v2.0`, and in `v2.1` once `v2.0.0` is released. Keep the next release's
milestone open; with none above the latest stable release the pull request's
milestone is left unchanged.

Full-release promotion and stable-to-dev synchronization should preserve
ancestry. Master currently has protection rules that must be reconciled with
that merge strategy by maintainers before a release. The skill must report any
block and must not bypass or modify branch protections.

## Versioning policy

The software version (`TMVersionDefault`) is decided only by these contracts:

| Contract | Covers |
| --- | --- |
| RPC | Methods, parameters, responses and their semantics |
| ABCI | Application methods, messages, return handling and app coordination |
| P2P and consensus | Message/channel formats, consensus rules and versions, proposer selection, peer compatibility |
| Block format | Serialization, hashes, signing and validity of blocks, votes and commits |

- **Major:** a backward-incompatible change to any of them. A new consensus
  version (for example `CONSENSUS_VERSION_3`) is a major even when a chain
  parameter activates it, as are changes older nodes cannot follow, removed or
  semantically changed RPC, and an `ABCISemVer` major.
- **Minor:** a backward-compatible extension, such as new optional fields, RPC
  methods or parameters that leave existing networks unchanged.
- **Patch:** fixes that change none of these contracts. A security or consensus
  fix is not automatically patch-safe; classify it by its contract effect.

Exported Go APIs, configuration and CLI (including removed settings and tightened
validation), tooling, CI and documentation do not affect the version; the
changelog describes them and any operator action. Persisted data is not versioned:
storage changes must migrate automatically and invisibly to operators, since most
data can be rebuilt by resync and rollback is an edge case. A change that needs a
manual migration blocks the release.

Protocol counters are reviewed separately; a software version bump does not
update them automatically:

- `ABCISemVer` is the ABCI contract's own SemVer. Drive (rs-tenderdash-abci)
  accepts `^major.minor` of its linked version.
- `P2PProtocol` changes with P2P messages or behavior.
- `BlockProtocol` changes only with the block format. Nodes enforce it strictly,
  so its bump also requires a major. It is a full hard fork and a red flag: it
  needs explicit confirmation from the release owner for that specific change,
  even within an otherwise authorized release.

## Validation and artifacts

Record baseline tag/SHA, source SHA, release version, protocol decisions,
Platform compatibility, tests, and final reviewed merge SHA in the release PR.
Use the repository PR template and generated/reviewed changelog. Full releases
must pass appropriate consensus, state/storage, and integration/upgrade tests
for their actual diff; a documentation-only preparation does not prove a
network upgrade safe.

Publish tags only at the reviewed release commit. Existing tags are immutable.
The signed-artifact helper verifies the exact tag/SHA and creates Linux amd64
and arm64 binaries with detached GPG signatures, tarballs, `SHA256SUMS`, and
`SOURCE_COMMIT`. Archives include the reviewed root license and any root NOTICE,
plus the local database license, provenance and NOTICE when present in that
source revision. It does not upload, overwrite assets, or select a release.

### Docker and GitHub publication

Before enabling publication, configure required reviewers for the GitHub
`release` environment and restrict deployments to the `dev` branch. Without
required reviewers, GitHub starts the publish job automatically. Configure
`DOCKERHUB_OIDC_CONNECTIONID` there and bind the Docker Hub connection to
`repo:dashpay/tenderdash:environment:release`. Grant Actions write access to
the GHCR package and retain run images through publication and retries.

**Use the approved workflow for every release, including hotfixes from
`master`.** Its `GITHUB_TOKEN` update does not trigger another release
workflow. Publishing by hand or with a personal token can start the older
`release: published` workflow at the tagged commit. That workflow can
overwrite the approved image and aliases without environment approval.
Updating `dev` alone leaves existing tags and other release branches unchanged.
Remove the old trigger on each maintained release branch. Once the legacy
publisher is retired, revoke its Docker Hub token and remove this repository's
access to both repository and organization copies of the old credentials.

1. Create a draft for the existing reviewed tag. Set the draft target to
   `dev` for GitHub's permission check. The existing tag still determines the
   build commit. Mark prereleases explicitly and attach the reviewed notes
   and any signed assets. Dispatch from `dev` with that exact tag.

   ```sh
   gh release create v2.0.0 --target dev --verify-tag --draft --notes-file NOTES
   gh workflow run docker.yml --ref dev -f tag=v2.0.0
   ```

2. Check the run summary against the reviewed commit and draft. The build
   uses the tag's peeled commit and explicit Docker `VERSION`, pushes both
   Linux architectures to GHCR, and checks the index, revision, version and
   build options. It passes the verified digest directly to the publish job.
3. Approve the `release` deployment only when the image and draft are ready.
   The serialized publisher uses workflow tools from the dispatch commit.
   GitHub limits draft listings to users with push access, so this job checks
   for exactly one matching draft and validates the prerelease flag before
   writing to Docker Hub. It copies the GHCR digest to `dashpay/tenderdash`,
   verifies the destination digest, architectures and labels, then updates any
   eligible aliases and verifies their digests. Finally it publishes that same
   draft, retaining its notes, assets and prerelease status.

A deployment waiting for approval can hold up all later publications,
including the `dev` image. If you abandon or replace a run, reject its pending
`release` deployment or cancel the waiting run in Actions before dispatching
a replacement. Check the run ID first to avoid interrupting an active copy.

Prereleases and older stable lines get only the exact version, without the
leading `v`. A stable version with no higher stable tag or published release
also gets `X.Y`, `X`, `latest` and GitHub's latest designation. The workflow
rechecks the remote tag, draft identity, update time and alias eligibility
during publication. Keep the draft and tags unchanged throughout approval
and publication. A failure can leave some Docker Hub tags updated. Inspect
both registries and GitHub before retrying. If the draft is still pending,
rerun the failed publish job to reuse the original build digest. A missing
digest or a changed source requires a new reviewed build. Never move a tag.

If GitHub rejects the final update with 403 or 404, check the
[release update permission requirements](https://docs.github.com/en/rest/releases/releases#update-a-release).
A target that changes workflow files relative to the default branch can require
workflow write access, which `GITHUB_TOKEN` cannot receive. Escalate to the
release owner with the verified image digest and draft ID. Leave the draft
unpublished while resolving the permission failure. Do not publish by hand
or substitute a personal token.

An empty tag input requests only the current `dev` image and `sha-<commit>`
on Docker Hub, through the same approval. Its version is
`unreleased-dev-<commit>`. A newer dev tip requires a fresh dispatch. Relevant
pull requests, including forks, run an amd64 smoke build with read-only
permissions and no publication.

Local checks for this workflow:

```sh
python3 -B -m unittest discover -s scripts/tests -p test_docker_metadata.py
sh scripts/test-local-gates.sh
python3 -m unittest discover -s scripts/release -p test_release.py
shellcheck scripts/release/build-artifacts.sh
```

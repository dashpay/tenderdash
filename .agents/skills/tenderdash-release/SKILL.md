---
name: tenderdash-release
description: Analyze or prepare a Tenderdash release for Dash Platform, choosing SemVer from actual history and compatibility changes; publish only when the user explicitly requests a release.
---

# Tenderdash release

Tenderdash is a Dash Platform component. Read the repository's `AGENTS.md`,
`RELEASES.md`, and the current PR template. This skill is the release workflow;
do not substitute a generic version-bump skill or infer versions from branch names.

An analysis, preparation, or release-PR request authorizes that scope only, not
tags, GitHub releases, image publication, or deployment. An explicit release
request may authorize those steps; honor its limits and existing approvals
without asking again. Never change protections, move an existing release tag,
or publish embargoed fixes without the coordinated disclosure authorization.

## Establish the release context

Resolve the intended Dash Platform version/network and operation: next release,
prerelease, or stable hotfix; release sources are defined in
[RELEASES.md](../../../RELEASES.md#branches-and-release-sources). Inspect live
refs, published tags/releases, and open release PRs before selecting commits.
Fetch the necessary refs/tags; do not trust stale local tracking refs or assume
the GitHub default is the release source.

- **Next release:** use `origin/dev` and record its exact SHA. Freeze that
  candidate; a later tip is a new candidate requiring review. The helper accepts
  that reviewed ancestor of the fetched integration tip without substituting
  newer commits. A temporary release branch can isolate a freeze.
- **Current-stable hotfix:** start from `origin/master` and its latest published
  tag in a feature branch. Plan the forward-port to dev as part of completion.
- **Another deployed Platform line:** stop until the supported-deployment
  decision is explicit. The helper validates only the two modes above; do not
  weaken it to admit another line.

Choose the latest **published stable tag reachable from the candidate** for the
compatibility baseline. Verify its commit and GitHub release are the intended
Platform lineage. If a newer stable release exists elsewhere, reconcile why it
is absent instead of using an older baseline silently. For a prerelease series,
also compare the preceding published prerelease to identify incremental changes;
the stable baseline still defines the aggregate compatibility change.

From the repository root, collect committed-tree evidence with:

```sh
python3 scripts/release/plan.py --mode next --source SOURCE_SHA --baseline vX.Y.Z > /absolute/artifact/path/release-evidence.json
# For an isolated stable fix candidate, use --mode hotfix instead.
```

Write evidence outside the checkout. The helper reads local Git state only; it
neither verifies remote publication nor chooses a version. Its preparation base
is not the eventual full-release PR target. Read its commits, complete net diff,
and stable patch-equivalence result; large diffs may be reviewed by affected
subsystem, but the version decision must cover the entire candidate.

## Decide compatibility and SemVer

Review code, tests, docs, and release history rather than trusting conventional
commit labels or counting `feat`/`fix` subjects. Inspect both individual changes
and the net baseline-to-candidate diff. A reverted feature absent from the net
tree is not a new feature; a patch-equivalent backport may already be released.
Explain cherry-picks, merges, existing release bumps, and partial reverts rather
than counting them twice. Pure release metadata is not a new compatibility change.

Classify the version and each protocol counter (`ABCISemVer`, `P2PProtocol`,
`BlockProtocol`) by the [versioning policy](../../../RELEASES.md#versioning-policy).
Review each versioned contract explicitly (RPC, ABCI, P2P/consensus, block format)
and explain whether each counter must change and why. Do not mechanically
increment every counter or use a major to conceal an unhandled network
compatibility change. List unversioned changes (Go API, configuration, CLI) with
their operator action for the changelog, and record the Dash Platform
integration: required Drive/ABCI/Dashmate updates, network activation,
mixed-version operation and operator rollout. Check against the deployed
Platform release: the ABCI range accepted by Drive's pinned `tenderdash-abci`
tag, the Tenderdash image dashmate pins, and whether dashmate's default
Tenderdash configuration passes any new configuration validation. Internal-only
work may need no release; do not manufacture a bump for an analysis request.

When `ABCISemVer` changes, check it against the `check_version` caret rule
(`^major.minor`) in `dashpay/rs-tenderdash-abci`: which existing apps still
accept the new Tenderdash, and which Tenderdash versions apps built on the new
crate reject.

Every release, not only an ABCI change, gets a matching rs-tenderdash-abci
release: Platform consumes Tenderdash through both the Docker image and the
crate tag. The crate's `major.minor` follows the Tenderdash release line, and
`proto/build.rs` defaults to the new Tenderdash version; `check_version`
enforces ABCI compatibility separately. Its patch level is independent of the
Tenderdash patch (e.g. rs-tenderdash-abci `v1.8.1` builds against Tenderdash
`v1.8.0`). During release preparation, open its PR before
tagging. It carries the crate version, proto default version and changelog, so
no separate version PR is needed. Its CI passes only once the Tenderdash tag
and Docker image exist (see [Update Dash Platform](#update-dash-platform)).

**Stop and ask** before bumping `BlockProtocol` or preparing a release that
changes it (full hard fork), even when the release was otherwise authorized, and
when a storage change needs manual migration.

If the diff contains unresolved compatibility questions, report them and defer
publication until the Platform/release owner resolves them.

Select the next unused `X.Y.Z` or `X.Y.Z-dev.N` consistent with the analysis and
published history. A continuation of a prerelease series increments its suffix;
if its compatibility scope changes, reconsider the core version. Promotion of an
unchanged prerelease uses its reviewed core version. Never reuse or retarget a
published version. Choose the rs-tenderdash-abci version at the same time from
its remote tags, releases and open release PRs, and recheck before publishing:
an existing tag matches only if its `proto/build.rs` default is this Tenderdash
version; resolve any conflict before publishing Tenderdash. Record baseline/source SHAs, rationale, affected contracts,
Platform rollout, and required tests in the release plan.

## Prepare the reviewable release

Work in an isolated feature/release checkout at the reviewed source SHA. Preserve
unrelated work. Update `TMVersionDefault` in `version/version.go` and
`info.version` in `rpc/openapi/openapi.yaml` to the chosen version (a test in
`version/` keeps them equal), and only the protocol versions justified above.
Prepare `CHANGELOG.md` from the reviewed changes, preserving existing release sections. Include the
version/date, meaningful user-facing changes, breaking behavior and migration;
exclude already-released patches and reverted effects. Commit prefixes can help
organize the notes but cannot replace diff review. Do not regenerate old history
or rewrite an existing release section.

Run formatting, relevant tests and lint, and the applicable Platform integration
and network-upgrade checks. Record exact commands, results, candidate tree, and
anything not verified. Signed binary building does not prove consensus or upgrade
compatibility. Fill every applicable repository PR-template section with the
compatibility rationale and validation, including AI attribution.

A prerelease preparation PR targets `dev`, a full-release PR promotes the frozen
candidate to `master`, and a stable patch PR targets `master`. Use a `release_*`
head branch for PRs into `master` to trigger Docker staging of the candidate
SHA; fork PRs cannot stage images. Follow the
promotion and branch-protection rules in [RELEASES.md](../../../RELEASES.md#branches-and-release-sources);
report a protection conflict instead of bypassing it. Stop after the requested
preparation or PR phase if no release publication was requested.

## Finalize an explicitly requested release

Verify the release PR is merged, identify its exact merge SHA, and inspect the
resulting tree/version/changelog against the reviewed candidate:
`git diff REVIEWED_HEAD MERGE_SHA` should be empty. Include any merge-time
differences in validation. Generate the release notes from the version's
section of `CHANGELOG.md` in the merged tree, plus a note on release artifacts
(Docker image, binaries or their absence, tag signing). Do not use a moving `master`/`dev` tip as
the tag target. Recheck remote tags and release drafts before acting.

For a new version, create the release tag explicitly at that reviewed merge SHA
(sign it when the project's release signing key is available), and push only
that tag using the authorized release workflow. If the tag already exists,
compare its peeled commit to the reviewed SHA and reuse it only on an exact
match; a mismatch stops the release. Never force-update or delete a release tag.
Create a draft GitHub release with `gh release create TAG --verify-tag --draft
--notes-file NOTES` (add `--prerelease` for `-dev.N`). Existing drafts must match
the same tag/SHA; inspect and reuse rather than deleting/recreating them. Look
drafts up by tag name: a draft's URL shows `untagged-…`, and its
`targetCommitish` (the default branch) is irrelevant once the tag exists.

Immediately after creating or reusing the draft, dispatch Docker staging (drafts
emit no release events):

```sh
gh workflow run docker.yml --ref dev -f source_ref=refs/tags/TAG
```

Use a workflow ref containing the build/promotion flow and the exact reviewed
tag as `source_ref`. After the run succeeds, copy the `Docker staging image:`
line from its job summary code block into the draft notes as a standalone plain
line. Save the draft with exactly one such line before publishing. Publication
uses that digest even if another run updates the GHCR SHA tag. A PR's head SHA
can differ from the merge SHA, so stage the exact release tag.
The release tag must itself contain the new workflow/helper: release events
execute the workflow at that tag, regardless of the staging workflow ref.

When signed binaries are required, run from a checkout with that exact tag:

```sh
bash scripts/release/build-artifacts.sh REPO TAG REVIEWED_MERGE_SHA OUTPUT_DIRECTORY
```

See [RELEASES.md](../../../RELEASES.md#validation-and-artifacts) for what it
produces; set `GPG_KEY_ID` to choose the key. Use a fresh output directory under
the user's artifact root, keep provenance, and verify checksums/signatures before
uploading to the matching draft. Compare existing assets rather than overwriting
them with `--clobber`. When no binaries are built, state which artifacts are
omitted in the release notes.

Publishing the draft triggers `.github/workflows/docker.yml`: it verifies the
recorded digest's revision, version, build options and both architectures, then
re-tags that exact digest on Docker Hub. A missing record, incompatible image or
failed promotion falls back to building the exact tag (tag and alias rules
in [RELEASES.md](../../../RELEASES.md#validation-and-artifacts)). Check that the
Platform rollout and release request authorize this publication. Before
publishing, record the digests of the stable aliases (`latest`, `X`, `X.Y`) and
the current stable version tag, e.g. with
`docker buildx imagetools inspect dashpay/tenderdash:TAG --format '{{.Manifest.Digest}}'`,
so you can compare them afterwards. After
publication, verify the remote tag SHA, release assets, image tags, labels,
digests and binary version, and that no stable alias moved unexpectedly. If asynchronous publishing fails, report the partial state and resume
only the missing step; do not move tags or repeat a completed release blindly.

Forward-port stable fixes and release metadata to dev with a reviewed merge or
focused equivalent changes, preserving next-version metadata and resolving
changelog conflicts deliberately.

## Update Dash Platform

This belongs to an explicit release request; a preparation-only request stops
before it. After the Tenderdash image is published, rerun the
rs-tenderdash-abci PR's CI; once it is merged, tag its chosen version on the
merge commit in `develop` and publish a GitHub release (a prerelease for
`-dev.N`).

Then open ONE draft PR in `dashpay/platform` that moves Platform to the new
version. It updates:

- the Tenderdash image dashmate pins in
  `packages/dashmate/configs/defaults/getBaseConfigFactory.js`. The target tag
  is the floating `X.Y` if it resolves to the new image once the Docker
  workflow's alias promotion has finished (a full release on the current stable
  line; check its digest), else the exact version tag. If
  the configured tag differs, change it and add a dashmate config migration
  that updates existing configs; otherwise leave the file unchanged;
- the crate tag in `packages/rs-drive-abci/Cargo.toml` and
  `packages/rs-drive-proof-verifier/Cargo.toml` (`tenderdash-abci`) and
  `packages/dapi-grpc/Cargo.toml` (`tenderdash-proto`); all three move together;
- `Cargo.lock` refreshed for those crates only
  (`cargo update -p tenderdash-abci -p tenderdash-proto`).

Find the current pins first (`git grep` the old tag and image version) rather
than assuming the paths above are complete. The image dashmate gets and the
crate tags must name the same release; never move one without the other.

Through the floating `X.Y` tag, dashmate deliberately picks up later stable
patch images before Platform bumps the crate: Drive checks ABCI compatibility,
not tag equality, and a stable patch must keep that contract
([versioning policy](../../../RELEASES.md#versioning-policy)).

Report the release/tag SHA, version decision, artifact links/provenance, the
rs-tenderdash-abci release, the Platform PR, and any unfinished rollout.

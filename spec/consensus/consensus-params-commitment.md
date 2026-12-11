# Full Consensus Parameter Commitment

**DRAFT.** This is a design proposal for the Tenderdash side of the change,
not implemented consensus behavior. A separate implementation change adds the
schema with its generated bindings, part of the application-version removal (see
[application version](#application-version-is-not-a-consensus-parameter)) and
the rule that a version 3 genesis sets the proposer liveness pair (see
[activation](#activation-and-ordinary-updates)); runtime support and activation
are deliberately deferred.
MUST, MUST NOT and SHOULD describe the target implementation.

The protocol-level content of this change is specified in the DIP
"Full Consensus Parameter Commitment for Platform"
([dashpay/dips#207](https://github.com/dashpay/dips/pull/207)), referred to
below as the commitment DIP: the hash rule per consensus version, the
`HashedParamsV2` snapshot and its canonical encoding, the activation and update
rules, the conformance vectors and the Platform side. The commitment DIP is
normative for that content: this page repeats a rule only where the implementation needs it, and
where it does, the commitment DIP wins. This page keeps
what belongs to Tenderdash: where the code stands today, ABCI semantics,
validation order, genesis handling and node behavior. Where a section below
only points to the commitment DIP, its heading stays so that existing links
resolve.

In this document FULL means effective `Version.ConsensusVersion >= 3`, and
LEGACY means a lower consensus version.

## Acceptance scenarios

The outcomes are defined by the commitment DIP; this table lists what the Tenderdash
implementation is accepted against.

| Scenario | Required result |
| --- | --- |
| Change any effective parameter, including evidence limits, timeout or threshold presence | The full commitment changes; a substituted snapshot fails authentication. |
| Equivalent complete state reached through different partial updates | Identical canonical bytes and hash; raw ABCI patches are never hashed. |
| Omit the version group in a partial update | Retain the current consensus version. Any update lowering it is rejected. |
| Raise the consensus version to 3 at height H | H-1 signs the full next-parameter hash; H uses the full current-parameter hash. |
| Attempt activation with incomplete groups or duration fields | Reject before accepting a candidate; unauthenticated legacy values cannot fill gaps. |
| Verify parameters of FULL history with a changed threshold (light client, RPC) | Authenticate each required height's parameters against that height's signed hash; the threshold is the one the authenticated parameters state. |
| Replay or restart across activation | Hash each height's parameters by their own consensus version; produce the original block IDs and verify the original signatures. |
| Receive unknown consensus versions, unsupported parameter fields or noncanonical snapshot bytes | Fail closed; never silently downgrade or omit a new parameter. |

## Existing commitment and threat boundary

At this proposal's base, `types/params.go:HashConsensusParams` hashes only
`Block.MaxBytes`, `Block.MaxGas`, `Version.ConsensusVersion` and, from
`CONSENSUS_VERSION_2`, the proposer liveness timeouts `Timeout.ProposerHeartbeat`
and `Timeout.ProposerSilence` through the existing `HashedParams` message. Evidence
limits, validator key types and voting threshold, synchrony bounds, the other
timeouts and ABCI rechecking are outside that digest. The
application version leaves consensus parameters entirely; see
[application version](#application-version-is-not-a-consensus-parameter).
Actual evidence proofs already contribute to `EvidenceHash`; this proposal adds
their configurable limits, not a second commitment to the proofs.

`Header.Hash` already includes `ConsensusHash` and `NextConsensusHash`. Its result
enters `BlockID.Hash`, the canonical block-ID digest, `CanonicalVote` and the
quorum-bound BLS signing digest. `Vote.SignBytes` in
[`proto/tendermint/types/types.go`](../../proto/tendermint/types/types.go) uses
[`libs/bytes/marshal.go`](../../libs/bytes/marshal.go)'s fixed-size field encoding,
not ordinary Protobuf wire encoding of the vote. Authenticating both parameter
hashes therefore needs no new signature field and no new `StateID` field. Preserve
that existing vote layout, fixed-width height/round encoding and signing domains. See
[signing](signing.md), [block headers](../core/data_structures.md#header),
[`types/block.go`](../../types/block.go),
[`types/canonical.go`](../../types/canonical.go) and
[`types/quorum_sign_data.go`](../../types/quorum_sign_data.go).

Attesting the number of distinct signers behind a raised application
voting-power threshold is a separate issue and out of scope; see the commitment
DIP.

## Impact of forged parameters today

A node bootstrapped by state sync takes `ConsensusParams` from its state
provider: the configured primary RPC server
([`internal/statesync/stateprovider.go:207`](../../internal/statesync/stateprovider.go))
or, with P2P state sync, its peers (`stateprovider.go:355`).
`verifyConsensusParams` (`stateprovider.go:509`) checks only the legacy
`HashedParams` subset above against the signed `ConsensusHash`,
and pins `Validator.VotingPowerThreshold` to the locally trusted genesis/InitChain
value (`stateprovider.go:522`,
[`internal/statesync/reactor.go:281`](../../internal/statesync/reactor.go)).
Every other value is taken on trust.

| Parameter | Forged lower or narrower | Forged higher or wider |
| --- | --- | --- |
| `evidence.max_age_*` (both) | Rejects valid evidence ([`internal/evidence/verify.go:53`](../../internal/evidence/verify.go)); halts on a committed block containing it. | Accepts expired evidence; its own proposals carrying it are rejected. |
| `evidence.max_bytes` | Rejects blocks with more evidence ([`internal/state/validation.go:103`](../../internal/state/validation.go)); halts on such a committed block. | Its proposals with more evidence are rejected. |
| `validator.pub_key_types` | Rejects valid validator updates (`validation.go:257`); halts at the next rotation. | Accepts key types honest nodes reject; it cannot commit alone, so this matters only if validators share the forged view. |
| `validator.voting_power_threshold` | Not forgeable at bootstrap: a mismatch with the pinned value fails state sync. If it were, the node would unlock on minority polkas (below). | Not forgeable at bootstrap; if it were, it would refuse valid polkas and commits (`vote_set.go:427`) and halt. |
| `synchrony.*` | Treats timely proposals as too early or late and prevotes nil ([`internal/consensus/state_data.go:402`](../../internal/consensus/state_data.go)). | Accepts untimely proposals. |
| `timeout.*` except the version 2 proposer liveness timeouts | Leaves rounds early and casts more nil votes (`state_data.go:729`, `:744`); local unsafe overrides take precedence. | Slower rounds; affects its own liveness. |
| `abci.recheck_tx` | Invalid transactions linger in the mempool and in its proposals ([`internal/state/execution.go:798`](../../internal/state/execution.go)). | Needless `CheckTx` load. |

Code references for the voting-power threshold: a lowered threshold cannot
finalize a commit on its own, because precommit finalization recovers a BLS
threshold signature, which needs the DKG threshold `QuorumTypeThresholdVotingPower`
([`types/vote_set.go:418`](../../types/vote_set.go), `:437`;
[`types/validator_set.go:603`](../../types/validator_set.go)). The prevote +2/3
quorum, the polka behind POL, uses the configurable `QuorumVotingThresholdPower`
(`vote_set.go:411`, `validator_set.go:580`) with no signature recovery, and a
polka unlocks validators across rounds
([`internal/consensus/state_prevoter.go:146`](../../internal/consensus/state_prevoter.go)).
The override from [#1052](https://github.com/dashpay/tenderdash/pull/1052)
permits a low threshold through genesis or `consensus_param_updates`. State sync
pins the threshold to the trusted local value (see above).

Forged values are stored, and later partial updates replace only the groups they
carry ([`types/params.go:505`](../../types/params.go)), so a halt survives a
restart; the full-node `ConsensusHash` check
([`internal/state/validation.go:40`](../../internal/state/validation.go)) covers
only the legacy subset, so nothing detects the forgery today. State sync is
unsupported in Tenderdash for Dash Platform, and this specification does not
require state sync to authenticate parameters (see
[Light verification and history](#light-verification-and-history)). The effect
analysis and the motivation are in the commitment DIP.

## Consensus version selects the hash rule

The hash rule per consensus version (legacy `HashedParams` below 3, `FullHash`
of the snapshot at 3, any other value rejected), the known-versions and
never-decrease checks, the rule that activation does not bump
`version.BlockProtocol`, and the activation mechanism are specified by the
commitment DIP, "Consensus version and the hash rule". Tenderdash implements
them as follows.

`CONSENSUS_VERSION_3` keeps the version 2 behavior, including the version 1
proposer selection (`NewHeightRoundProposerSelector`) and proposer liveness, and
adds the full commitment. Segregated witness
([#1673](https://github.com/dashpay/tenderdash/pull/1673)) activates at the same
version, so both changes share one hard fork. Same-block randomness
([#1582](https://github.com/dashpay/tenderdash/pull/1582),
[#1583](https://github.com/dashpay/tenderdash/pull/1583)) is planned for
`CONSENSUS_VERSION_4`.
`NewProposerSelector`
([`internal/consensus/versioned/selectproposer/proposer_selector.go:59`](../../internal/consensus/versioned/selectproposer/proposer_selector.go))
MUST map version 3 accordingly; today it rejects every value above 2.

* **Known versions only.** `ValidateConsensusParams` rejects a
  `Version.ConsensusVersion` that is negative or above `MaxConsensusVersion`
  ([`types/params.go:440`](../../types/params.go),
  [#1684](https://github.com/dashpay/tenderdash/pull/1684)). The commitment DIP
  requires the check at genesis, `InitChain` and every update, and the
  implementation of version 3 MUST raise `MaxConsensusVersion` to 3.
* **Never decrease.** Where an ABCI update is merged and validated
  ([`internal/state/current_round_state.go:172`](../../internal/state/current_round_state.go)),
  reject any candidate whose consensus version is lower than the current one.
  `ValidateConsensusParams` sees only the candidate, so this check compares the
  current and candidate parameters. This changes today's behavior, which
  accepts any decrease, including 1 to 0. The same check covers a
  `ResponseInitChain.consensus_params` against the genesis value.
* **Activation.** The application returns `consensus_param_updates` with
  `version.consensus_version = 3`, as e2e testnets do with
  `consensus_version_updates`
  ([`test/e2e/pkg/manifest.go:63`](../../test/e2e/pkg/manifest.go)). A genesis
  document without a version group resolves to version 0
  ([`types/params.go:156`](../../types/params.go)) and therefore LEGACY.
* **No `BlockProtocol` bump.** `Header.ValidateBasic` requires every header's
  `Version.Block` to equal the binary constant
  ([`types/block.go:477`](../../types/block.go)), state takes that constant at
  genesis and rollback
  ([`internal/state/state.go:38`](../../internal/state/state.go),
  [`internal/state/rollback.go:77`](../../internal/state/rollback.go)) and
  otherwise copies it from trusted headers in state sync, and peers must match it
  ([`types/node_info.go:148`](../../types/node_info.go)).
* **Version group replacement.** `UpdateConsensusParams` replaces the whole
  version group ([`types/params.go:517`](../../types/params.go)). A group sent
  only to set the removed `app_version` decodes with `consensus_version` 0, so
  it is a decrease and is rejected; omitting the group retains the version.

## Complete snapshot and frozen mapping

The seven groups, the exhaustive mapping of snapshot tags 1 to 19 to the
effective parameters with their Protobuf types, the proposer liveness pair, the
two witness parameters and the ordering and presence rules are specified by the
commitment DIP, "The parameter set". Tenderdash implements them as follows.

The schema is `HashedParamsV2` in
[`proto/tendermint/types/params.proto`](../../proto/tendermint/types/params.proto),
added by the implementation, a flat message built from a validated, fully
resolved effective `ConsensusParams` value after the normal ABCI candidate update
and completion rules. The effective sources are the Go fields of
`types.ConsensusParams`: `Block.MaxBytes`, `Block.MaxGas`, `Block.MaxWitnessBytes`,
`Block.WitnessRetention`, `Evidence.MaxAgeNumBlocks`, `Evidence.MaxAgeDuration`,
`Evidence.MaxBytes`, `Validator.PubKeyTypes`, `Validator.VotingPowerThreshold`,
`Version.ConsensusVersion`, `Synchrony.MessageDelay`, `Synchrony.Precision`,
`Timeout.Propose`, `Timeout.ProposeDelta`, `Timeout.Vote`, `Timeout.VoteDelta`,
`Timeout.ProposerHeartbeat`, `Timeout.ProposerSilence` and `ABCI.RecheckTx`.
`Version.AppVersion` is removed and therefore not committed (see
[application version](#application-version-is-not-a-consensus-parameter)). The
commitment DIP states when the schema is frozen.

Tags 16 and 17 commit the proposer liveness pair in effect, as
`TimeoutParams.TimeoutParamsOrDefaults`
([`types/params.go:219`](../../types/params.go)) derives it. At version 3 or
later both values are explicit and positive, and an update merges each of the two
on its own: an absent one is kept, a present value sets it and a present `0` is
rejected. Below version 3 an update naming only one of the two clears the other,
which is then derived from the named one rather than retained
([`types/params.go:542`](../../types/params.go)).
The commitment DIP requires conformance vectors for snapshots whose pair is named in one field, in both and in neither; node tests cover how an update sets the pair.

Tags 18 and 19 commit `BlockParams` fields 4 and 5, which segregated witness
([#1673](https://github.com/dashpay/tenderdash/pull/1673)) defines; its
specification sets their validation rules, including that a non-zero value
requires consensus version 3. Until segregated witness is implemented, both
are zero, which forbids witnesses, and the snapshot omits them as zero scalars.
`types.BlockParams` carries them and Tenderdash rejects a non-zero
`max_witness_bytes` or `witness_retention` until segregated witness is
implemented (see
[Integration and implementation sequence](#integration-and-implementation-sequence)).

## Canonical bytes and domain

`FullHash`, the domain prefix and the rules of `EncodeV2` are specified by the
commitment DIP, "Canonical bytes and hash". Stable-marshaler options in the
source schema support the implementation but are not the cross-language
definition. The shared
[conformance vectors](https://github.com/dashpay/tenderdash/blob/feat/consensus-params-v3-hash/spec/consensus/consensus-params-commitment-vectors.json)
(`spec/consensus/consensus-params-commitment-vectors.json`) are kept in this
repository, next to the tests that read them; the commitment DIP embeds
one vector, links the file and requires implementations to reproduce them.

## Activation and ordinary updates

The height table, the rule that the update raising the consensus version to 3
supplies all seven groups and every duration, the merge rule of the voting-power
threshold, the genesis requirements and the rule for
`ResponseInitChain.consensus_params` are specified by the commitment DIP,
"Activation and ordinary updates". Tenderdash implements them as follows.

* **Validation order.** Validate completeness before any completion routine can
  fill omissions, which prevents an earlier unauthenticated legacy parameter
  from seeding the first full snapshot. Then validate the complete candidate
  after normal ABCI processing, and require the proposer and the validator to
  derive identical next commitments before acceptance.
* **Genesis.** Genesis validation rejects a genesis at consensus version 3 or
  later that leaves `timeout.proposer_heartbeat` or `timeout.proposer_silence`
  unset or `0`, and Tenderdash fills in no values. Every other duration is either required or, when its whole group is omitted,
  filled with defaults when the genesis loads, so
  `RequestInitChain.consensus_params` then carries every duration. A genesis
  below version 3 may still leave the pair unset.
* **`ResponseInitChain.consensus_params`.** Tenderdash checks a response that
  raises the version from below 3 to 3 or later for completeness before merging
  (a proposer liveness duration counts as named only when positive),
  because the merged result always holds the genesis values, then validates the
  genesis parameters merged with the response before it stores them.
* **Merge rule.** An update merges as follows, and a value that is illegal as a
  parameter is rejected after the merge.
  * An absent group keeps its value, at every version.
  * A present group whose fields carry no presence on the wire (`block`,
    `evidence`, `validator.pub_key_types`, `version`, `abci`) replaces the whole
    group: a field it leaves out is `0`, which sets `0` where that is valid and is
    rejected otherwise.
  * For a field that carries presence (the synchrony and timeout durations, the
    voting-power threshold and, from version 3, the proposer liveness pair) an
    absent field keeps its value and a present one sets it, `0` included.
  * A field that must be positive is therefore rejected when an update sets it
    to `0`. The exceptions are the versions below 3, where an
    absent threshold in a present validator group clears the override and the
    proposer liveness pair is set as a pair (see
    [proposer liveness](./consensus-proposer-liveness.md#parameters)).
* **Voting-power threshold.** `UpdateConsensusParams` merges the threshold by
  presence only for a merged result at version 3 or later, as the commitment DIP
  specifies, and keeps the whole-group replacement below it. At version 3 or
  later, `valsetUpdate` derives the candidate validator set's live voting
  threshold from the merged parameters, even when membership does not change.
* **Persistence.** Persist the selected current and next states atomically with
  their normal block application state; restart and replay MUST recover the
  original transition.

## Light verification and history

State sync is unsupported in Tenderdash for Dash Platform and out of scope of this
specification: nothing here requires the state providers to authenticate
parameters, and a node that uses state sync gets no guarantee from the full
commitment.

The commitment DIP states how a verifier selects the hash rule and which claims
it may not trust. For Tenderdash light clients and RPC, authenticate parameters at the height whose `ConsensusHash` is used; if using a
prior header's `NextConsensusHash`, bind it to the successor height. Do not infer
authenticity from structural validation, a claimed response height or a claimed
version of 3 or higher. Preserve Dash Core quorum membership, key and quorum-hash
verification; `ValidatorSet.Hash` alone does not commit every member or a
voting-power override.

For LEGACY history, retain existing quorum-binding defenses;
FULL is not a reason to weaken verification of old blocks. Keep each historical
hash variant applicable to its original protocol and height. Old clients that
do not know version 3 cannot safely follow activation: interoperability is an
upgrade requirement, not a fallback to legacy verification.

## Application version is not a consensus parameter

`ConsensusParams.Version.AppVersion` (`VersionParams.app_version`, field 1) is
removed. The legacy `HashedParams` never included it, so no historical or LEGACY
hash changes, and the removal needs no activation height.

The implementation does the following:

1. **Schema.** Field 1 and the name `app_version` are reserved in `VersionParams`;
   `types.VersionParams.AppVersion` and its conversions are removed.
2. **Block header.** `ResponsePrepareProposal.app_version` is the only source of
   `Header.Version.App`, and the commitment DIP requires it to be non-zero.
   `ResponsePrepareProposal.Validate`
   already rejects zero ([`abci/types/types.go:275`](../../abci/types/types.go),
   called at [`internal/state/execution.go:302`](../../internal/state/execution.go)),
   so the proposer cannot produce a proposal without it. The value enters
   `StateID.AppVersion` ([`types/block.go:553`](../../types/block.go)) and is signed.
   Tenderdash does not check `Version.App` on non-proposers
   ([`internal/state/validation.go:114`](../../internal/state/validation.go)); the
   commitment DIP puts that check on the application.
3. **Example applications.** The kvstore example and the e2e application do not
   send the field in parameter updates.
4. **InitChain.** `RequestInitChain.consensus_params` carries no application
   version, and Tenderdash adds no dedicated field for it. The application
   determines its initial protocol version itself (see the commitment DIP);
   Tenderdash passes the genesis `app_state` unchanged in
   `RequestInitChain.app_state_bytes`.
5. **Compatibility.** Protobuf decoding ignores field 1 sent by older applications
   in `InitChain`, `PrepareProposal` or `ProcessProposal` parameter updates, and in
   stored parameters. Genesis JSON containing
   `consensus_params.version.app_version` still loads, because
   [`types/genesis.go`](../../types/genesis.go) decodes with lenient
   `json.Unmarshal`, but the value is ignored and not passed to InitChain or
   written back. Generated ABCI clients drop the field, which requires a
   coordinated application release.

**Breaking for Dash Platform.** Platform selected its starting `PlatformVersion`
from `RequestInitChain.consensus_params.version.app_version`. It determines its
initial protocol version itself before it upgrades to a Tenderdash without this
field; the commitment DIP specifies how ("Application version" and "Initial
protocol version").

The following remain for the implementation:

1. **Node state.** Remove `State.Version.Consensus.App`, its height-0 write from
   `ResponseInfo` and its use in `State.MakeBlock`
   ([`internal/state/state.go:296`](../../internal/state/state.go)). Then
   `RequestPrepareProposal.version` carries only the block version and that field's
   comment changes. The `ver > 0` guard at `execution.go:325` becomes an
   unconditional assignment. The shared `tendermint.version.Consensus` message
   keeps `app` because `Header.Version` uses it.
2. **Node info.** Take `NodeInfo.ProtocolVersion.App` from
   `ResponseInfo.app_version`, which the handshake already returns
   ([`internal/consensus/replay.go:318`](../../internal/consensus/replay.go),
   [`node/node.go:563`](../../node/node.go)), instead of from state
   ([`node/node.go:582`](../../node/node.go),
   [`node/setup.go:447`](../../node/setup.go) for seeds, which have no application
   and report 0). Peer compatibility checks only the block version
   ([`types/node_info.go:148`](../../types/node_info.go)).

## Integration and implementation sequence

1. Keep the version assignment consistent. `CONSENSUS_VERSION_2` is proposer
   liveness, which hashes its two timeouts in the legacy `HashedParams`; the
   snapshot of the commitment DIP covers them as tags 16 and 17. This document and segregated witness
   ([#1673](https://github.com/dashpay/tenderdash/pull/1673)) both activate at
   `CONSENSUS_VERSION_3`, one hard fork; the segregated witness parameters are
   tags 18 and 19 of that snapshot, and whichever merges second updates the
   other's specification text. Same-block randomness
   ([#1582](https://github.com/dashpay/tenderdash/pull/1582),
   [#1583](https://github.com/dashpay/tenderdash/pull/1583)) is planned for
   `CONSENSUS_VERSION_4`. Version 3 MUST NOT activate until the runtime of both
   is implemented, including the full hash and the never-decrease check. Any
   parameter merged before activation MUST be added to the mapping of the commitment DIP, the schema and
   the vectors before freezing them, and every merged legacy hash variant MUST be
   preserved for replay.
2. Raise `MaxConsensusVersion` to 3 in the existing version range check.
   Implement the never-decrease check (also between
   the genesis parameters and `ResponseInitChain.consensus_params`; test that a
   response lowering the genesis version, including to 0, is refused and one
   keeping or raising it is accepted), conversions,
   defaults and equality in `types/params.go` and ABCI/state messages, and map
   version 3 in `NewProposerSelector`. Carry `BlockParams` fields 4 and 5 in
   `types.BlockParams` and its conversions, rejecting non-zero values until
   segregated witness is implemented. `Equals` currently omits voting-threshold
   presence/value; include it to avoid incorrect empty/no-op shortcuts.
3. Implement the canonical snapshot encoder and dispatch `HashConsensusParams` by
   consensus version; retain the existing legacy encoder. Wire current/next hashes
   through `internal/state/current_round_state.go`, `internal/state/validation.go` and
   proposal/block validation. Enforce the complete transition in genesis/InitChain
   and proposal processing; for InitChain, validate the genesis parameters merged
   with `ResponseInitChain.consensus_params`. Recompute derived validator thresholds, including
   clearing a prior positive override when an update sets the threshold to `0`;
   do not depend on a membership update to perform this reset. Known items:
   `UpdateConsensusParams` replaces the whole validator group, so an absent
   threshold clears the override instead of keeping it
   ([`types/params.go:514`](../../types/params.go)); merge the threshold by
   presence for updates whose merged result is at version 3 or later, and keep
   the whole-group replacement below it. Test both: below version 3 an absent
   threshold in a present validator group clears the override; from version 3
   (the activating update included) it keeps it. `valsetUpdate` keeps the copied threshold when the merged value is
   unset ([`internal/state/current_round_state.go:329`](../../internal/state/current_round_state.go),
   `:346`); at version 3 or later derive it from the merged parameters, and keep
   the copied value below it.
4. Update persisted-state conversions, replay and startup handling. Audit RPC,
   light-client and SDK consumers for consensus-version transport and height
   binding. State sync providers are out of scope.
5. Publish cross-language vectors and run the tests below. Coordinate an explicit
   H, deploy before H-1, exercise mixed-version rejection on a test network, and
   permit activation only after all blockers and acceptance tests pass.

## Required verification before runtime release

The conformance vectors, the coverage of every mapped field and the encoding
tests are specified by the commitment DIP, "Test Vectors", and run against the
vectors file of this repository. The tests below concern node behavior.

| Area | Required tests |
| --- | --- |
| Updates | Different patches reaching the same state hash equally; omitted groups and fields retain their values in every ordinary update (the activating update names every group and duration, the voting-power threshold apart); invalid values, unknown consensus versions, unsupported fields and any consensus-version decrease, including a present version group with 0, fail closed. |
| Transition | Complete H-1 proposal accepted, incomplete transition rejected; current/next hashes at H-2/H-1/H agree across proposer, validators, stored state and RPC. With unchanged members, an update (activating or later) with an absent threshold keeps a positive override, `0` clears it and resets the derived threshold, and a positive value replaces it; an update without a validator group keeps it. Below version 3, a present validator group with an absent threshold still clears the override. Complete genesis at consensus version 3 works. An InitChain response raising the version from below 3 is checked for completeness on its own: complete accepted (an absent threshold keeps the genesis value), missing group or duration rejected; a response lowering the genesis consensus version rejected, whatever the genesis version. |
| Authentication | Substitute each previously unhashed field in RPC responses that a light client verifies; correlate response height and signed header. State sync is not tested: it is unsupported. |
| Application version | Proposal with zero `app_version` rejected; legacy hashes unchanged; field 1 from an old application and in genesis JSON ignored. |
| Recovery | Replay and restart before/at/after H; historical signature/block-ID vectors unchanged; persisted consensus version and optional threshold survive round trips. |
| Quorum and policy | Retain Core-backed membership/key binding and all legacy trust defenses; do not claim raised-threshold signer-count attestation. |

## Tracking

No dedicated GitHub issue was found for the complete commitment at drafting.
This committed plan is the implementation tracker. Related work:
[#1442](https://github.com/dashpay/tenderdash/pull/1442) (legacy state-sync trust),
[#1476](https://github.com/dashpay/tenderdash/issues/1476) (peer/height correlation),
[#1546](https://github.com/dashpay/tenderdash/issues/1546) (deferred evidence) and
[#1547](https://github.com/dashpay/tenderdash/pull/1547) (evidence mode).

<sub>🤖 Co-authored by [Claudius the Magnificent](https://github.com/lklimek/claudius) AI Agent</sub>

# Full Consensus Parameter Commitment

**DRAFT.** This page describes the Tenderdash side of the full commitment.
The main implementation is in [#1692](https://github.com/dashpay/tenderdash/pull/1692),
[#1694](https://github.com/dashpay/tenderdash/pull/1694) and
[#1695](https://github.com/dashpay/tenderdash/pull/1695).
[#1715](https://github.com/dashpay/tenderdash/pull/1715) enables version 3.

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
| Change any effective parameter, including evidence limits, a timeout or the numeric voting-power threshold override | The full commitment changes; a substituted snapshot fails authentication. |
| Equivalent complete state reached through different partial updates | Identical canonical bytes and hash; raw ABCI patches are never hashed. |
| Omit the version group in a partial update | Retain the current consensus version. Any update lowering it is rejected. |
| Raise the consensus version to 3 at height H | H-1 signs the full next-parameter hash; H uses the full current-parameter hash. |
| Attempt activation with a missing group, duration or voting-power threshold | Reject before accepting a candidate; unauthenticated legacy values cannot fill gaps. |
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
adds the full commitment. [Prunable signatures](https://github.com/dashpay/tenderdash/pull/1673)
(similar to Bitcoin's Segregated Witness, BIP 141) activate at the same version,
so both changes share one hard fork. Same-block randomness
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
Every valid FULL conformance snapshot contains both positive durations. Node
tests cover how partial updates merge them and how legacy parameters derive
defaults.

Tags 18 and 19 commit `BlockParams` fields 4 and 5. The prunable signatures
specification ([#1673](https://github.com/dashpay/tenderdash/pull/1673)) defines
the fields and their validation rules. Earlier binaries that omit both fields
from `types.BlockParams` discard them in ABCI updates. Tenderdash now retains
and rejects non-zero values until [#1715](https://github.com/dashpay/tenderdash/pull/1715)
enables version 3. That change permits positive values only at version 3 or
later. Canonical encoding omits either field when its effective value is zero.
A zero `max_witness_bytes` forbids witnesses.

## Canonical bytes and domain

`FullHash`, the domain prefix and the rules of `EncodeV2` are specified by the
commitment DIP, "Canonical bytes and hash". Stable-marshaler options in the
source schema support the implementation but are not the cross-language
definition. The shared
[conformance vectors](consensus-params-commitment-vectors.json)
(`spec/consensus/consensus-params-commitment-vectors.json`) are kept in this
repository, next to the tests that read them; the commitment DIP embeds
one vector, links the file and requires implementations to reproduce them.

## Activation and ordinary updates

The height table, the rule that the update raising the consensus version to 3
supplies all seven groups, every duration and the voting-power threshold, the
merge rule of the threshold, the genesis requirements and the rule for
`ResponseInitChain.consensus_params` are specified by the commitment DIP,
"Activation and ordinary updates". Tenderdash implements them as follows.

* **Validation order.** Validate completeness before any completion routine can
  fill omissions, which prevents an earlier unauthenticated legacy parameter
  from seeding the first full snapshot. Then validate the complete candidate
  after normal ABCI processing, and require the proposer and the validator to
  derive identical next commitments before acceptance.
* **Genesis.** At every version, the genesis merges under the merge rule below,
  with `DefaultConsensusParams` as the base instead of the parameters in force.
  An absent group keeps the defaults. A stated group without field presence
  (`block`, `evidence`, `abci`, `version`) replaces the defaults: a field the
  genesis leaves out is `0`. A stated `validator` group that omits
  `pub_key_types` uses an empty list, which is rejected. A field with
  presence, such as a synchrony or timeout duration, overlays the defaults: an
  absent field keeps its default and a stated value sets it, `0` included.
  Validation then rejects an illegal value, naming the
  field. For example, a stated `evidence` group that omits `max_age_duration`
  sets it to `0`, which is rejected. A `synchrony` group stated as `{}` supplies
  no duration and keeps the defaults, while a stated `0` duration is rejected.
  A group given only as `null` counts as omitted; a later `null` for the same
  key keeps an earlier object. A FULL genesis, at consensus version 3 or later,
  itself states `consensus_params.validator.threshold`, `0` for the quorum-type
  default or a positive override, and positive `timeout.proposer_heartbeat` and
  `timeout.proposer_silence`. The defaults contain no proposer liveness
  duration, so Tenderdash fills in no value and genesis validation rejects an
  absent or `0` value, including through an omitted or empty `timeout` group.
  The merged result is then a complete, validated snapshot, and at version 3
  or later `RequestInitChain.consensus_params` carries every duration and the
  voting power threshold. Below version 3,
  the genesis may leave the pair and threshold unset, and the merge rule's
  exceptions for the threshold and the liveness pair apply unchanged.
* **`ResponseInitChain.consensus_params`.** Tenderdash checks a response that
  raises the version from below 3 to 3 or later for completeness before merging
  (a proposer liveness duration counts as named only when positive),
  then validates the genesis parameters merged with the response before it stores
  them. Every supplied response update resulting in FULL explicitly sets
  `validator.voting_power_threshold`, even if genesis set it. Omitting
  `consensus_params` retains the validated genesis parameters.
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
* **Voting-power threshold.** After FULL activation, ordinary block updates
  retain the override if the validator group or threshold is absent. An explicit
  `0` restores the quorum-type default and a positive value sets the override.
  Below version 3 a supplied validator group replaces the whole group. The
  FULL snapshot stores the resolved value as a plain `uint64` in tag 8.
  The canonical encoding omits this tag for a zero override. At version 3 or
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

The node stores the last committed header's application version. It supplies
that value in `RequestPrepareProposal.version.app`, or `0` before the first
block. `NodeInfo.ProtocolVersion.App` reports `ResponseInfo.app_version`.
`sync_info.latest_app_version` reports the latest committed header's application
version. Seeds report `0` for the application version because they have no
application. Peer compatibility checks the block protocol version.

## Integration and implementation sequence

1. Keep the version assignment consistent. `CONSENSUS_VERSION_2` is proposer
   liveness, which hashes its two timeouts in the legacy `HashedParams`; the
   snapshot of the commitment DIP covers them as tags 16 and 17. This document and prunable signatures
   ([#1673](https://github.com/dashpay/tenderdash/pull/1673)) both activate at
   `CONSENSUS_VERSION_3`, one hard fork; the prunable signatures parameters are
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
   `types.BlockParams` and its conversions. Accept positive witness limits only
   from consensus version 3. Include the threshold in parameter equality checks.
3. Implement the canonical snapshot encoder and dispatch `HashConsensusParams` by
   consensus version; retain the existing legacy encoder. Wire current/next hashes
   through `internal/state/current_round_state.go`, `internal/state/validation.go` and
   proposal/block validation. Enforce the complete transition in genesis/InitChain
   and proposal processing; for InitChain, validate the genesis parameters merged
   with `ResponseInitChain.consensus_params`. Recompute derived validator thresholds, including
   clearing a prior positive override when an update sets the threshold to `0`;
   do not depend on a membership update to perform this reset. Test that an
   absent threshold in a supplied validator group clears the override below
   version 3 and retains it in a later ordinary FULL block update. Test that
   activation requires an explicit threshold.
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
| Updates | Different patches reaching the same state hash equally. Absent groups and absent presence-bearing fields retain their values under the merge rule and its version exceptions. A supplied block group omitting `max_gas` sets it to `0`. Invalid values, unknown versions, unsupported fields and version decreases fail closed. |
| Transition | A complete H-1 update is accepted, and missing groups, durations or threshold are rejected. Current and next hashes at H-2, H-1 and H agree across proposer, validators, stored state and RPC. FULL genesis and every supplied InitChain update resulting in FULL explicitly set the threshold. An omitted InitChain update retains the validated genesis parameters. Explicit `0` selects the quorum-type default and a positive value overrides it. |
| Authentication | Substitute each previously unhashed field in RPC responses that a light client verifies; correlate response height and signed header. State sync is not tested: it is unsupported. |
| Application version | Proposal with zero `app_version` rejected; legacy hashes unchanged; field 1 from an old application and in genesis JSON ignored. |
| Recovery | Replay and restart before/at/after H; historical signature/block-ID vectors unchanged; persisted consensus version and resolved FULL threshold survive round trips. |
| Quorum and policy | Retain Core-backed membership/key binding and all legacy trust defenses; do not claim raised-threshold signer-count attestation. |

## Tracking

No dedicated GitHub issue was found for the complete commitment at drafting.
This committed plan is the implementation tracker. Related work:
[#1442](https://github.com/dashpay/tenderdash/pull/1442) (legacy state-sync trust),
[#1476](https://github.com/dashpay/tenderdash/issues/1476) (peer/height correlation),
[#1546](https://github.com/dashpay/tenderdash/issues/1546) (deferred evidence) and
[#1547](https://github.com/dashpay/tenderdash/pull/1547) (evidence mode).

<sub>🤖 Co-authored by [Claudius the Magnificent](https://github.com/lklimek/claudius) AI Agent</sub>

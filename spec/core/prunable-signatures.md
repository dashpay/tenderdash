# Prunable signatures

> **Status: draft.** The rules are implemented on `dev`, in no released
> version, except the [witness trust anchor](#block-sync), which is proposed in
> [#1716](https://github.com/dashpay/tenderdash/pull/1716). They apply from
> `CONSENSUS_VERSION_3`, the hard fork that also activates the
> full consensus parameter commitment
> ([#1593](https://github.com/dashpay/tenderdash/pull/1593)), whose
> protocol-level rules (the `HashedParamsV2` snapshot, its encoding and the
> activation and update rules) are in the DIP
> [Full Consensus Parameter Commitment for Platform](https://github.com/dashpay/dips/pull/207).
> "Today" on this page means the protocol without these rules. The rationale,
> the rejected alternatives and the open questions are in
> [ADR D002](../../docs/architecture/adr-d002-prunable-signatures.md).

## Overview

Today a transaction is one opaque byte string. Its signatures and proofs are
part of that string, so they count against the block size limit, are stored
with the block for as long as the block is stored, and are sent to every node
that syncs it.

With prunable signatures (similar to Bitcoin's Segregated Witness,
[BIP 141](https://github.com/bitcoin/bips/blob/master/bip-0141.mediawiki)),
a client submits two byte strings:

- the **transaction**, which says what to do and stays in the block;
- the **witness**, which proves that the transaction is authorized
  (signatures, public keys, proofs).

The witnesses of a block travel and are stored next to the block, in a
**witness sidecar**. The block commits to the sidecar, and validators need it
to vote. By default a node keeps a sidecar for as long as its block; an
operator may opt in to deleting sidecars of blocks older than the retention window, which a
consensus parameter sets as a minimum and a node setting may extend, and a node that
syncs old blocks may be configured to skip them.

A transaction that has a witness commits to it in a
[witness envelope](#witness-envelope) that Tenderdash defines: a marker byte,
a version byte and the SHA-256 hash of the witness, followed by the
application's bytes. Tenderdash checks the hash before the application sees
the pair, so the transaction hash names the witness too and names only one
pair. Tenderdash interprets nothing else of
either byte string: the application defines the split and validates
witnesses. The witness itself is stored, served and deleted apart from the
block.

The rules on this page do not change the layout of the header, the way
headers, `DataHash` and transactions are hashed, or light blocks. A chain that does not
activate these rules keeps the same bytes and the same hashes. After
activation, a block without a sidecar is encoded and hashed as today, so it has
today's bytes and hashes for the same field values. The values can differ: the
header at the activation height commits to the new parameters, and the
`LastBlockID` of a block that follows a block with a sidecar names a part-set
header that covers that block's witness commitment.

## Terms and digests

| Term | Definition |
| --- | --- |
| Transaction (`tx`) | An entry of [`Data.Txs`](./data_structures.md#data). Unchanged. |
| Witness | Bytes attached to one transaction. Not empty exactly when the transaction is an envelope. |
| Envelope | A transaction whose first byte is `ENVELOPE_MARKER`: the form of every transaction that has a witness ([Witness envelope](#witness-envelope)). |
| `TxID` | `SHA256(tx)`. This is the existing transaction hash (`Tx.Hash`). An envelope commits to its witness, so the `TxID` names the witness too and names one pair only. |
| Witness sidecar | The encoded [`WitnessData`](#witnessdata) of one block: one witness per transaction. |

A block **has a sidecar** when at least one of its transactions has a non-empty
witness, that is, when it contains an envelope.

## Data structures

### Witness envelope

```text
envelope     = ENVELOPE_MARKER || ENVELOPE_VERSION || witness_hash || body
witness_hash = SHA256(witness)
```

| Name | Value | Meaning |
| --- | --- | --- |
| `ENVELOPE_MARKER` | `0xff` | First byte of every transaction that has a witness |
| `ENVELOPE_VERSION` | `0x01` | Layout of the envelope: the 32 bytes after the version are the witness hash |

`witness_hash` is the 32-byte SHA-256 hash of the witness bytes, with no
length in front, and `body` is the rest of the transaction, which belongs to
the application. A pair `(tx, witness)` is **well formed** when either:

- `tx` does not start with `ENVELOPE_MARKER`, which includes an empty `tx`,
  and `witness` is empty; or
- `tx` is an envelope of a known `ENVELOPE_VERSION`, at least 34 bytes long,
  `witness` is not empty, and `SHA256(witness)` equals `witness_hash`.

Every other pair is malformed: a transaction without the marker beside a
witness, an envelope beside an empty witness or a witness of another hash, an
envelope shorter than 34 bytes, and an envelope of an unknown version.
Tenderdash checks this rule wherever it holds both byte strings, before any
ABCI call that would carry them. A transaction without a witness keeps
today's form and today's bytes. Under `CONSENSUS_VERSION_3` an application
MUST NOT give a transaction that starts with `ENVELOPE_MARKER` any other
meaning ([requirement 6](#application-requirements)).

### WitnessData

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witnesses | repeated bytes | Witness of each transaction of the block, in the order of `Data.Txs`. | 1 |

Content rules:

- `len(witnesses) == len(Data.Txs)`; entry `i` is at the position of
  transaction `i`.
- Entries may be empty, but at least one is not.

Encoding rules. The sidecar is the canonical protobuf encoding of
`WitnessData`: for each entry in order, the byte `0x0a`, the entry's length as
a minimal varint, and the entry's bytes, an empty entry included. Nothing else
is allowed. A node accepts sidecar bytes only if they are identical to the
canonical encoding of the value they decode to. This makes acceptance
independent of how lenient a protobuf decoder is, and leaves no room for bytes
the application never sees.

Part rules. Let `L` be the length of the sidecar; `0 < L <= Block.MaxWitnessBytes`.
The sidecar is cut into [parts](./data_structures.md#part) like a block
([MakeParts](./encoding.md#makeparts)), and the cut is fixed:

- `Total = ceil(L / BlockPartSizeBytes)`;
- every part except the last is exactly `BlockPartSizeBytes` (65,536 bytes)
  long, and the last is between 1 and `BlockPartSizeBytes` bytes long;
- for every part, `Proof.Index == Part.Index < Total` and
  `Proof.Total == Total`.

Consensus and block sync therefore derive the same part-set header from the
same bytes. A node stores and serves the sidecar as the bytes that were
committed. A part that breaks these rules is handled as described under
[Receiving the proposal](#receiving-the-proposal).

### Block

One optional field is added to the [Block](./data_structures.md#block):

| Name | Type | Description | Validation | Field Number |
| --- | --- | --- | --- | --- |
| WitnessPartSetHeader | [PartSetHeader](./data_structures.md#partsetheader) | Part count and Merkle root of the parts of the sidecar. | Absent, and not encoded, when the block has no sidecar. Otherwise `Hash` is of length 32 and `0 < Total <= ceil(Block.MaxWitnessBytes / BlockPartSizeBytes)`. | 6 |

This field is the block's commitment to its witnesses. It is part of the
encoded block, so the block's own part-set header covers it, and with it the
`BlockID` that validators sign and the next header's `LastBlockID`.

The sidecar itself is not part of the block. It is not counted in
`Block.MaxBytes` and its bytes are not covered by `BlockID.PartSetHeader`.

### Proposal

One optional field is added to the
[Proposal](./data_structures.md#proposal) and to its sign bytes:

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `Proposal` | witness_part_set_header | [PartSetHeader](./data_structures.md#partsetheader) | Equal to `Block.WitnessPartSetHeader` of the proposed block. Absent when the block has no sidecar. | 10 |
| `CanonicalProposal` | witness_part_set_header | `CanonicalPartSetHeader` | The same value, covered by the proposer's signature. Absent, and not encoded, when the block has no sidecar. | 8 |

A proposal without the field is encoded and signed as today. The field lets a
node download witness parts and block parts at the same time, and check each
witness part against a value the proposer signed.

### ConsensusParams

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| [BlockParams](./data_structures.md#blockparams) | max_witness_bytes | int64 | Maximum length of the sidecar of one block. `0` forbids witnesses. | 4 |
| [BlockParams](./data_structures.md#blockparams) | witness_retention | int64 | Minimum number of the latest blocks whose sidecars a node keeps: the [retention window](#storage-and-pruning). A node may keep more. | 5 |
| [VersionParams](./data_structures.md#versionparams) | `CONSENSUS_VERSION_3` | enum value | Enables the rules on this page, together with the full parameter commitment. | 3 |
| `HashedParamsV2` | block_max_witness_bytes | int64 | `Block.MaxWitnessBytes`, hashed into `Header.ConsensusHash`. | 18 |
| `HashedParamsV2` | block_witness_retention | int64 | `Block.WitnessRetention`, hashed into `Header.ConsensusHash`. | 19 |

In the JSON of the genesis document the two `BlockParams` fields are
`consensus_params.block.max_witness_bytes` and
`consensus_params.block.witness_retention`, decimal strings like `max_bytes`
(Go tags `json:"max_witness_bytes,string"` and `json:"witness_retention,string"`).

- `max_witness_bytes >= 0`.
- While `max_witness_bytes > 0`,
  `max_bytes + max_witness_bytes <= MaxBlockSizeBytes - 1,048,576`, that is,
  at most 103,809,024 bytes. A block together with its sidecar is then
  smaller than a block alone may be today, and the bounds that are sized for
  one block keep holding, such as the memory a node needs for one proposal.
  A parameter set with `max_witness_bytes == 0` keeps today's limits, at
  every consensus version.
- `max_witness_bytes > 0` and `witness_retention > 0` each require
  `consensus_version >= CONSENSUS_VERSION_3`.
- `witness_retention >= 0`, and `witness_retention > 0` while
  `max_witness_bytes > 0`. Each network chooses its value; Tenderdash has no
  default, and no parameter update replaces a zero or an absent value by one.
- Activating prunable signatures requires both parameters, stated explicitly and
  positive: the update that raises the consensus version to 3 and a genesis at
  consensus version 3 or higher name `max_witness_bytes > 0` and
  `witness_retention > 0`, and after merging the genesis with
  `ResponseInitChain` both parameters MUST remain positive in the effective
  initial parameters when the chain starts at consensus version 3 or higher;
  Tenderdash rejects any other. A later ordinary update may set
  `max_witness_bytes` back to `0`, as below.
- Under `CONSENSUS_VERSION_3`, `ConsensusHash` is the hash of the complete
  `HashedParamsV2` snapshot of the full parameter commitment
  ([#1593](https://github.com/dashpay/tenderdash/pull/1593)). The two
  parameters are tags 18 and 19 of that snapshot, whose 19 tags the DIP
  [Full Consensus Parameter Commitment for Platform](https://github.com/dashpay/dips/pull/207)
  lists in "The parameter set". A zero
  value is omitted, as for every scalar of the snapshot that has no presence. The legacy
  `HashedParams` gains no field: below version 3 both parameters are zero.
- Field number 3 of `BlockParams` is left unused: upstream Tendermint used it
  for `time_iota_ms`.
- A `BlockParams` group in a consensus parameter update replaces all four of
  its fields, `max_bytes`, `max_gas`, `max_witness_bytes` and
  `witness_retention`, as a present group replaces the whole group today. An
  application that changes one of them resends the others. A field it leaves
  out is zero. Leaving out both witness fields forbids witnesses and sets the
  retention to zero; leaving out only `witness_retention` while
  `max_witness_bytes` is positive makes the update invalid.

`Block.MaxBytes` keeps its meaning. While `max_witness_bytes > 0`, the space
for transactions (`MaxDataBytes`) is reduced by 42 bytes, the largest encoding
of `Block.WitnessPartSetHeader`. While it is zero, `MaxDataBytes` is computed
as today.

The ABCI connection between Tenderdash and the application MUST carry the
largest request that the parameters in force allow, encoding overhead
included: for example a `RequestProcessProposal` for a block of `max_bytes`
with a sidecar of `max_witness_bytes`. This concerns both ends of the
connection, Tenderdash's and the application's. These rules MUST NOT be
activated, and neither limit raised, while the ABCI connections of the
network's nodes cannot carry the resulting requests and a proposer's
`ResponsePrepareProposal` at those limits.

Responses are not bounded by `Block.MaxBytes` or `Block.MaxWitnessBytes`: data
that only a response carries, such as events and transaction results, has no
limit in the parameters. Witnesses appear in a response only in the records of
`ResponsePrepareProposal`. The application keeps its responses within the
limit of the transport, as it has to today. A proposer's
`ResponsePrepareProposal` carries every transaction and witness of the block,
so the transport has to carry it at the parameters in force as well.

## Activation

The rules on this page apply to the block at height `H` when the consensus
parameters in force at `H` have
`Version.ConsensusVersion >= CONSENSUS_VERSION_3`. The application turns them on
with a consensus parameter update.

| Height | Parameters in force | Effect |
| --- | --- | --- |
| `A` | old | The application returns the update. `Header(A).NextConsensusHash` commits to the new parameters. Block `A` follows the old rules and has no sidecar. |
| `A + 1` and later | new | The rules on this page apply. Blocks may have sidecars once `Block.MaxWitnessBytes > 0`. |

The DIP [dashpay/dips#207](https://github.com/dashpay/dips/pull/207) ("Activation and ordinary updates") calls these two heights `A`
and `H`; the Tenderdash side of the commitment calls them `H-1` and `H`.

- Version 3 activates the rules on this page and the full parameter commitment
  ([#1593](https://github.com/dashpay/tenderdash/pull/1593)) together, as one hard fork.
  Same-block randomness
  ([#1583](https://github.com/dashpay/tenderdash/pull/1583)) is not part of
  it; it is planned for `CONSENSUS_VERSION_4`.
  The update returned by block `A` raises the consensus version to 3 and MUST
  satisfy the activation rule of the full commitment (the DIP
  [dashpay/dips#207](https://github.com/dashpay/dips/pull/207), "Activation and
  ordinary updates", and its Tenderdash side in
  [#1593](https://github.com/dashpay/tenderdash/pull/1593)): it supplies all seven parameter groups and every
  duration field, and explicitly sets `validator.voting_power_threshold`, with
  `0` selecting the quorum-type default. Tenderdash rejects an incomplete
  update. The application
  must hold these complete values itself: no ABCI request after `InitChain`
  carries the parameters in force. Its block group
  carries `max_witness_bytes` and `witness_retention`, both positive. Later updates may be
  partial: they are merged into the last complete parameters, and the
  complete result is hashed. A block group present in any update still
  replaces all four of its fields.
- Every validator must run software that implements `CONSENSUS_VERSION_3`
  before height `A`: block `A` already commits to the new parameters.
- A node MUST refuse a parameter update to a consensus version it does not
  implement, and stop. Software released before this rule does not behave
  that way, which is one more reason to upgrade every node first.
- An update that lowers the consensus version is invalid at every height, as
  the DIP [dashpay/dips#207](https://github.com/dashpay/dips/pull/207) ("Consensus version and the hash rule") requires, so a chain never
  leaves version 3 for a lower one. A node that replays a chain with a decrease in
  its history rejects that block under this rule, so such a chain can be
  upgraded only if its consensus version history never decreases. `max_witness_bytes` may be set back to `0`;
  this forbids witnesses in new blocks and changes nothing about stored ones.
- A chain may start at `CONSENSUS_VERSION_3`. The rules on this page then
  apply from its initial height, its first block may have a sidecar, and no
  block is an activation block. The parameters in force at the initial
  height are layered with today's mechanism, and no field is added for it:
  1. Tenderdash's defaults (`DefaultConsensusParams`) when the genesis
     document has no consensus parameters;
  2. otherwise the genesis parameters, in which a synchrony or a timeout
     group that is entirely zero takes the defaults (`Complete`). A group
     that states one of its durations states them all: one left out, such as
     `vote_delta`, is zero, and the genesis is refused. The
     completion happens in memory; the genesis file is not rewritten.
     Tenderdash sends these genesis parameters in `RequestInitChain`, as
     before; it does not fill the proposer liveness pair. A genesis at
     consensus version 3 or higher states `proposer_heartbeat` and `proposer_silence`, as the DIP [dashpay/dips#207](https://github.com/dashpay/dips/pull/207)
     ("Activation and ordinary updates") requires. It also explicitly sets
     `validator.threshold` and both positive witness limits. Tenderdash
     includes those values in the request;
  3. then the update the application returns in `ResponseInitChain`, merged
     as `UpdateConsensusParams` merges any update: an absent group keeps its
     value; a present block, evidence, version or ABCI group replaces the
     whole group, so a block group without the witness parameters sets both
     to zero; a present validator group replaces `pub_key_types`, and its
     `voting_power_threshold` must be explicit in any supplied update whose
     effective version is 3 or higher. Zero selects the quorum-type default.
     Omitting `ResponseInitChain.consensus_params` retains the validated genesis
     parameters. Synchrony
     and timeout are taken one duration field at a time, with the proposer
     liveness durations (`proposer_heartbeat` and `proposer_silence`) taken
     as a pair under the legacy version 2 rule (below consensus version 3)
     and merged independently by presence when the effective consensus
     version is 3 or higher (an absent field keeps its previous value, a
     present one sets it, and the merged values MUST be positive and valid,
     with `proposer_silence > proposer_heartbeat`; setting either to `0` is
     rejected). A response may not lower the genesis consensus
     version. One that raises it from below 3 to 3 or higher is treated as an
     activation update: it names every parameter group, every duration and the
     voting-power threshold. Tenderdash validates the
     genesis parameters merged with it.

  Presence of single fields of the other groups is out of scope. The merged
  result MUST be the complete, validated snapshot that the DIP [dashpay/dips#207](https://github.com/dashpay/dips/pull/207)
  ("Activation and ordinary updates") requires of such a chain; there is no
  activating update to check completeness later. After merging the genesis
  parameters with `ResponseInitChain`, if the chain starts at consensus
  version 3 or higher, both `max_witness_bytes` and `witness_retention` MUST
  remain positive; Tenderdash rejects the effective initial parameters if
  either is zero (for example, when `ResponseInitChain` returns a block group
  without them). Later ordinary updates may disable witnesses by setting
  `max_witness_bytes` to `0`.
- Proposer selection and proposer liveness under version 3 are those of
  version 2.
- Replay and sync apply to each height the parameters that were in force at
  that height.

While witnesses are forbidden (`consensus_version < 3` or
`max_witness_bytes == 0`):

- below `CONSENSUS_VERSION_3` a node ignores a block's
  `WitnessPartSetHeader` (field 6) as earlier releases do: they skip it as
  an unknown field, whatever its wire type or content, and a field that
  cannot be skipped makes the block undecodable, as there. A block that
  carries field 6 is judged as the same block without it and keeps the block
  ID of its committed bytes. Rejecting it would let new and old nodes judge
  the same block differently. A well-formed `witness_part_set_header`
  (field 10) of a proposal is ignored too. Known limitation: a node decodes
  the new fields of existing consensus messages (`Proposal` field 10,
  `NewValidBlock` fields 6 and 7) strictly at every version, so a malformed
  value fails the whole message, where earlier releases skip it. Earlier
  releases never send these fields;
- at `CONSENSUS_VERSION_3` or higher, a block with a `WitnessPartSetHeader`,
  or a proposal with a `witness_part_set_header`, is invalid;
- the mempool rejects a transaction that arrives with a non-empty witness;
- at `CONSENSUS_VERSION_3` or higher, the mempool also rejects an envelope,
  which cannot be well formed without a witness, and a block that contains
  one is invalid;
- no ABCI request carries a witness, and no node accepts a witness part.

## Block validity

These checks are added to the
[proposal-validity summary](../consensus/consensus-transitions.md#proposal-validity-summary).
Like the other rules on this page, they apply from `CONSENSUS_VERSION_3`;
below it a block is validated as today and its `WitnessPartSetHeader` is
ignored ([Activation](#activation)).

On the block alone, wherever a block is validated:

1. `Block.WitnessPartSetHeader` is absent, or witnesses are allowed at this
   height and the field is within its bounds. A field that is present is
   checked against the bounds, `Total == 0` included; it is never read as
   absent.
2. The encoded block, as committed, is at most `Block.MaxBytes` long.
   Consensus checks this today while it collects block parts; block sync
   checks it too wherever these rules apply.
3. `Block.WitnessPartSetHeader` is present exactly when at least one
   transaction of the block is an [envelope](#witness-envelope). This needs
   no sidecar, so it holds also where witnesses are omitted.

On the sidecar, wherever a sidecar is validated:

1. Every part has a valid positional proof under
   `Block.WitnessPartSetHeader`: `Part.Index == Proof.Index < Total` and
   `Proof.Total == Total` are checked first, and then the Merkle proof
   against `Hash`. The Merkle check alone does not bind the position.
2. Every part has the length the fixed cut gives its index
   ([part rules](#witnessdata)).
3. The assembled bytes are at most `Block.MaxWitnessBytes` long and are the
   canonical encoding of a `WitnessData`. The number of entries is checked
   against `len(Data.Txs)` while decoding, before memory is allocated for
   them.
4. `len(witnesses) == len(Data.Txs)`, and every pair of a transaction and the
   witness at its position is [well formed](#witness-envelope). Since the
   block has a sidecar, at least one of its transactions is an envelope.

A part that fails check 1 is an invalid message; that is the sender's fault.
A part that passes check 1 under the witness header of the assembled block is
the committed one, so a sidecar that fails check 2, 3 or 4 makes the block
invalid. No peer is blamed for it: the bytes are the ones the block commits
to.

Two blocks can have the same header, and so the same hash, and different
sidecars. They differ in `Block.WitnessPartSetHeader` and therefore in
`BlockID.PartSetHeader`. Consequently:

- a cached result of block validation says nothing about the sidecar; sidecar
  validity is established for the exact block each time it is needed;
- a cached result of the checks on the block alone is reused only for a block
  with the same `Block.WitnessPartSetHeader`; a key built from the header hash,
  the header, the last commit and the core chain lock does not ensure this;
- the locked block stands in for a committed block only when their complete
  `BlockID`s match. If header hashes alone were compared, the locked block
  would replace the downloaded block each time it arrives, and the node could
  never apply the commit;
- a `ProcessProposal` result is reused only for the same complete `BlockID`
  and the same witness mode, witnesses supplied or `witnesses_omitted`, never
  for the same header hash alone, in consensus and in block sync. A result
  reached with `witnesses_omitted` is never reused when a retry supplies the
  witnesses.

A consensus version that changes `StateID` between the polka and the commit
MUST define which complete `BlockID` the two comparisons above use.

Whether the witnesses authorize the transactions is decided by the application
in [`ProcessProposal`](#processproposal).

## Consensus

Changes to the [consensus protocol](../consensus/consensus.md).

### Creating the proposal

Changes to [Creating the proposal](../consensus/consensus-happy-path.md#3a-creating-the-proposal-proposer-only):

1. The mempool is reaped within the block's byte and gas budget, as today, and
   within `Block.MaxWitnessBytes` for the witnesses, counted as they will be
   encoded in the sidecar.
2. `PrepareProposal` receives the witnesses and the witness budget, and
   returns one witness with every transaction record
   ([PrepareProposal](#prepareproposal)).
3. The proposer builds the sidecar from the included records, in their final
   order. If at least one witness is not empty, it encodes the sidecar, cuts
   it into parts and sets `Block.WitnessPartSetHeader`. The block is then cut
   into parts as today. The proposer checks the length of the encoded block
   against `Block.MaxBytes`; the check of the `PrepareProposal` response
   alone does not ensure it, because it sums the raw lengths of the
   transactions. A block that does not fit is not proposed, as when
   `PrepareProposal` returns an invalid response.
4. The proposal carries `witness_part_set_header` and is signed.
5. The proposer sends the `Proposal`, the block parts and the
   [witness parts](#consensus-channel). Its own witness parts go through the
   write-ahead log like its own block parts.
6. The proposer re-proposes a timely recorded valid block with its `POLRound`
   even when its sidecar is missing. The proposer prevotes nil until it holds a
   valid sidecar for that block. It builds a new block if it has verified that
   this block's sidecar is invalid or if the recorded block is not timely.

### Receiving the proposal

Changes to [Receiving the proposal and block](../consensus/consensus-happy-path.md#4-receiving-the-proposal-and-block):

1. A proposal's `witness_part_set_header` is checked against the bounds of
   `Block.WitnessPartSetHeader` at the proposal's height ([Block](#block))
   before anything is allocated for it. A proposal that fails is invalid,
   like a proposal with an invalid `POLRound`. When a proposal with the field
   is accepted and the node has verified the proposer's signature on it, the
   node creates a witness part set from the field, unless one for the same
   header is under way. A node can also accept a proposal without verifying
   its signature, when it lacks the proposer's public key and a commit
   matches the proposal. The commit's `BlockID` does not cover the field, so
   such a proposal MUST NOT create a witness part set.
2. A node that holds an assembled block which is the target of a commit or of
   a polka creates the witness part set from `Block.WitnessPartSetHeader`,
   unless one for the same header is under way. This covers a node without a
   matching proposal, and a node whose proposal did not create the set (step
   1). It announces the new set with `NewValidBlock`, so that peers send,
   also again, the witness parts it lacks. `NewValidBlock` never creates a
   witness part set: it only tells which witness parts a peer holds.
3. When the node holds both the proposal and the assembled block, whichever
   arrived last, the proposal's `witness_part_set_header` must equal
   `Block.WitnessPartSetHeader`, both absent included. If they differ, the
   proposal is dropped, as it is when the block ID differs. The witness part
   set follows the block: one created from the dropped proposal for another
   header is replaced.
4. A witness part is accepted only into a witness part set that is under way.
   Check 1 of [Block validity](#block-validity), position and Merkle proof,
   is applied on arrival; a failure is charged to the sender's invalid-proof
   budget, as for block parts. A part that passes check 1 and fails check 2
   shows that the header it was checked against commits to a non-canonical
   cut. The sender is not charged, and the node stops collecting parts for
   that header. If the header was read from the assembled block, the block is
   invalid; for the target of a commit, this is an invalid committed block
   ([Applying a commit](#applying-a-commit)). If the header is known only from
   a proposal, the proposal is invalid, and nothing is concluded about a
   block or a commit until the block is assembled and its own header is
   found equal (step 3). A witness part that arrives when no witness part set
   is under way is dropped, like a block part in the same situation.
5. The sidecar is validated ([Block validity](#block-validity)) once both its
   last part and the assembled block are held, whichever arrives last.
6. The proposal is complete when, in addition to the present conditions, the
   block has no sidecar or its sidecar is held and valid:

   `complete() ≡ Proposal ≠ nil ∧ ProposalBlock ≠ nil ∧ (¬hasSidecar(ProposalBlock) ∨ ProposalWitness ≠ nil) ∧ (Proposal.POLRound < 0 ∨ Prevotes(POLRound).HasTwoThirdsMajority())`

`Block.MaxWitnessBytes` adds to the data that must reach validators within the
propose timeout. The application has to account for it when it sets
`TimeoutParams` and `SynchronyParams`.

### Processing a block

**Rule.** In consensus, a block that has a sidecar is passed to
`ProcessProposal` only together with its valid sidecar. Consensus never sets
[`witnesses_omitted`](#processproposal).

The rule holds on every path that processes a block, not only when a proposal
completes:

- prevote, including the prevote sent when the propose timeout expires: a
  block whose sidecar is not held and valid gets a nil prevote;
- precommit and relock, including for a block that arrived after the node's
  own prevote;
- polka processing and vote-extension processing;
- applying a commit.

A validator therefore never signs a non-nil prevote, a precommit or a vote
extension for a block with a sidecar unless the application accepted that
block with its witnesses. A proposer that withholds the sidecar gets nil
prevotes, like a proposer that withholds block parts.

A sidecar that becomes held and valid re-evaluates whatever was waiting for the
block, exactly as the arrival of the last block part does today, including
when the node has already prevoted or precommitted nil: the proposal can
complete, a polka block is processed so that precommits for it verify, and a
parked commit is tried. Without the valid sidecar, a node precommits nil, as
it does without the block.

A sidecar belongs to one block, identified by its `BlockID`. It is kept for as
long as that block's parts are kept: as the proposal block, the valid block,
the locked block or the target of a commit. It is discarded with them and never
attached to another block.

### Applying a commit

Changes to [Commit handling](../consensus/consensus-commit.md).

A commit is verified against the block as today; the sidecar plays no part in
that. A node applies a committed block that has a sidecar only when it holds
the valid sidecar. Until then the commit stays parked, as it does today while
the block is missing, and the node downloads witness parts for the commit's
block like block parts.

A node whose peers cannot supply the sidecar cannot advance through consensus.
Consensus does not fall back to block sync on its own, so the operator has to
restart the node into [block sync](#block-sync). Block sync
then obtains sidecars older than its peers' retention windows from
[archive nodes](#storage-and-pruning); a trust anchor is an optional shortcut
that skips them.

For a committed block, a sidecar that matches `Block.WitnessPartSetHeader` and
is invalid, a witness part that shows a non-canonical cut under the block's
own witness header, or a `ProcessProposal` rejection with the witnesses
supplied, means that the signers committed an invalid block. The node reports
it the way it reports a committed block that the application rejects today,
and stops. It MUST NOT process that
block with witnesses omitted. It SHOULD keep the block, the commit and the
offending sidecar bytes or part locally for diagnosis. These rules do not make
them durable.

### Gossip

Witness parts are gossiped like block parts. For every peer, a node tracks the
witness part-set header and the witness parts the peer holds for its current
target, next to the block part-set header and block parts it tracks today. It
learns them from the proposals it exchanges with the peer and from
[`NewValidBlock`](#consensus-channel), refreshes them on the same occasions,
and serves witness parts from the same sources: the current proposal, the valid
or locked block, and, for a committed height, the store.

### Write-ahead log and storage

Witness parts, the node's own and those received from peers, are logged and
replayed like block parts.

When a block is saved, its sidecar and its [witness status](#storage-and-pruning)
are saved in the same atomic write, before the end of the height is logged.
After a crash a node can then tell a sidecar that was never stored from one
that was lost.

## ABCI

The witness additions are new protobuf fields, so an application built against
the earlier ABCI version keeps working with them until activation, which it
controls. That claim covers the witness fields only. The ABCI version is
raised, so that an application can refuse an earlier Tenderdash in `Info`, and
an application's `Info` check must accept the new version range, or it refuses
this Tenderdash at the handshake. The application version is no longer a
consensus parameter: the application determines its initial protocol version
itself in `InitChain`, so an application that took it from the parameters must
make that migration before Tenderdash is upgraded. Both are deployment
prerequisites for Dash Platform, also below version 3; a generic application also needs the
[upgrading notes](../../UPGRADING.md). `RequestPrepareProposal.version.app`
carries the last committed header's application version, or `0` at the
initial height. `P2PProtocol` and `BlockProtocol` keep their values.
`witnesses_omitted` is an assertion by Tenderdash on its own application
connection; it is not a proof.

### CheckTx

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestCheckTx` | witness | bytes | Witness of the transaction. Not empty exactly when the transaction is an envelope. | 3 |

Tenderdash sends only [well-formed](#witness-envelope) pairs: the witness of
an envelope matches its hash. The application validates the witness in [`CheckTx`](../abci/methods.md#checktx)
for `CheckTx_New`. Tenderdash passes the witness with `CheckTx_Recheck` too;
whether the application verifies it again is the application's choice.

### PrepareProposal

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestPrepareProposal` | witnesses | repeated bytes | Witnesses of `txs`. Either empty, when no transaction has a witness, or one entry per transaction. | 14 |
| `RequestPrepareProposal` | max_witness_bytes | int64 | Budget for the sidecar of this block. | 15 |
| `TxRecord` | witness | bytes | Witness to include at this transaction's position. | 3 |

Changes to [`PrepareProposal`](../abci/methods.md#prepareproposal):

- `max_tx_bytes` keeps its meaning and counts transactions only.
- The sidecar built from the `UNMODIFIED` and `ADDED` records must fit in
  `max_witness_bytes`. Tenderdash validates this like the other response
  limits.
- A record is matched to a mempool transaction by its `tx` bytes alone. The
  application returns the witness the transaction commits to. Every
  `UNMODIFIED` and `ADDED` record MUST be a [well-formed](#witness-envelope)
  pair; Tenderdash validates this like the other response limits.
- `witness` is ignored in `REMOVED` and `DELAYED` records.
- The application MUST mark a transaction that the block's witnesses do not
  authorize as `REMOVED`.

### ProcessProposal

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestProcessProposal` | witnesses | repeated bytes | Witnesses of `txs`. Either empty or one entry per transaction. | 15 |
| `RequestProcessProposal` | witnesses_omitted | bool | The block has a sidecar and Tenderdash does not supply it. | 16 |
| `RequestProcessProposal` | witness_part_set_header | [PartSetHeader](./data_structures.md#partsetheader) | `Block.WitnessPartSetHeader` of the block. Absent when the block has no sidecar. | 17 |

Changes to [`ProcessProposal`](../abci/methods.md#processproposal):

- With `witnesses_omitted = false`, every pair is well formed: Tenderdash
  checked the sidecar first ([Block validity](#block-validity)). The
  application validates the witnesses. If any transaction is not authorized
  it MUST answer `REJECT`.
- With `witnesses_omitted = true`, `witnesses` is empty. The application MUST
  NOT validate witnesses and MUST NOT reject the block for lacking them. It
  executes the block as if every transaction were authorized.

Tenderdash sets `witnesses_omitted` only in the two cases defined under
[Synchronization](#synchronization).

### FinalizeBlock

`RequestFinalizeBlock.block` is the block without its sidecar. It carries
`Block.WitnessPartSetHeader`. Witnesses are not sent to
[`FinalizeBlock`](../abci/methods.md#finalizeblock).

Witnesses are checked in `CheckTx`, `PrepareProposal` and `ProcessProposal`,
never in `FinalizeBlock`. Tenderdash finalizes a block only after the
application accepted it in `ProcessProposal`, with its witnesses or, in the
cases defined under [Synchronization](#synchronization), with
`witnesses_omitted`. `FinalizeBlock` executes every transaction of the block
as authorized, on every path: a commit in consensus, block sync, handshake
replay, and an execution that the application repeats because its execution
context belongs to another block.

### ExtendVote and VerifyVoteExtension

No field is added. These requests identify a block by `hash`, which blocks
that differ only in their sidecars share; at most one of them has witnesses
that match the commitments of its transactions. For a block the application
accepts, the execution context they are answered from and the vote extensions
do not depend on the witnesses or on `witness_part_set_header`
([requirement 1](#application-requirements)).

- Tenderdash calls `ExtendVote` only for the block that the application
  processed last, identified by its complete `BlockID`, as it does today.
- A precommit whose extensions the application accepts counts only towards
  its own complete `BlockID`. Tenderdash precommits or applies that block
  only after it has processed the block with its valid sidecar.

### Application requirements

These are added to the [application requirements](../abci/app-requirements.md).

1. **Witnesses decide validity and nothing else.** For a block the application
   accepts, execution is a function of the request without `witnesses`,
   `witnesses_omitted` and `witness_part_set_header`, and of the last
   committed state. This covers every field of `ResponseProcessProposal`, the
   events included, the execution context that later calls for the same block
   rely on (`ExtendVote`, `VerifyVoteExtension` and `FinalizeBlock`), and the
   vote extensions. `witness_part_set_header` is an input only to the verdict
   of `ProcessProposal`, accept or reject.
2. **An unauthorized transaction invalidates the block.** The application never
   accepts a block that contains a transaction its witnesses do not authorize,
   not even with an error code for that transaction. Otherwise a node that
   executes the block without witnesses could not reproduce the result.
3. **Anything execution depends on is in the transaction.** If fees depend on
   the size or kind of a witness, the transaction declares it and the
   application checks the declaration against the witness when the witness is
   present.
4. **Witnesses are not malleable.** The application MUST ensure that nobody
   without the signing keys can turn one valid witness, by itself, into a
   different valid one for the same transaction. That takes strict parsing with no padding and
   no ignored bytes, and signature checks that exclude equivalent encodings of
   one signature. Otherwise a relaying node could replace a witness with
   another valid one and the witness hash of the envelope with that witness's
   hash, and so give the same authorization another `TxID` and size.
5. **A witness cannot be reused.** What the witnesses of a block prove MUST
   cover the bytes of every transaction they authorize, except the witness
   hash of the envelope, which cannot be signed and which Tenderdash checks
   against the witness instead. A witness then cannot authorize any other
   transaction.
6. **A transaction with a witness is an envelope.** The application puts
   every transaction that has a witness in the
   [witness envelope](#witness-envelope), and under `CONSENSUS_VERSION_3`
   gives a transaction that starts with `ENVELOPE_MARKER` no other meaning.
   Tenderdash checks the envelope and never sends a pair that fails it, so
   the `TxID` names exactly one witness, and the entry at a position
   authorizes only the transaction at that position. The application need
   not check the hash again.
7. **A verdict belongs to a block and its witnesses.** `hash` does not
   identify the sidecar a proposal carries: a proposal with the same header
   can carry a sidecar whose witnesses do not match, and `hash` does not cover
   every other field of the request either. An application reuses a verdict of
   `ProcessProposal` only for an identical request on the same last committed
   state, and otherwise processes the block again. A
   verdict reached with `witnesses_omitted` is thus never reused for a request
   that supplies them. The execution context of an accepted block does
   not depend on the witnesses or their header (requirement 1), so it may
   stay keyed as today; `ExtendVote` and `VerifyVoteExtension` are answered
   from it. `FinalizeBlock` relies on the verdict and checks no witness.

A divergence between validated and omitted execution stops the node that omits
witnesses when it changes a hash in the header: the app hash, the results hash
(code, data and gas used of each result), `NextValidatorsHash` (the quorum hash
and the threshold public key) or `NextConsensusHash`. Any other divergence goes
unnoticed on that node, for example in events, or in a validator update that
only refreshes the public key shares of the same quorum. Applications should test both paths against each
other, and test that a block with the same header and witnesses that do not
match is rejected, and compare the complete responses and the vote extensions.

## Mempool

- A mempool entry is a pair `(tx, witness)`. `mempool.max-tx-bytes` limits the
  sum of their lengths, and the pool's total size counts both. The capacity of
  the mempool channel is computed for one pair of that size.
- A pair fits when its witness is empty, or when the witness, encoded as one
  sidecar entry with its tag and length, is at most `Block.MaxWitnessBytes`
  long. A pair that does not fit is not admitted. The limit is the one in
  force when the pair is installed, checked under the lock that installs it,
  so a `CheckTx` that started before a reduction cannot install a pair that no
  longer fits.
- When the limit in force for the next height is lower than before, the
  mempool removes the pairs that no longer fit in the update after the commit,
  whether or not `ABCI.RecheckTx` is enabled.
- The mempool checks that a received pair is
  [well formed](#witness-envelope) before anything else. A malformed pair is
  dropped without `CheckTx` and without a fee, never enters the mempool, and
  leaves no trace in the cache: its `TxID` may name the matching pair.
- A well-formed pair is the only pair its `TxID` can name, so `TxID` is the
  only identifier of a pair and, from this check on, the mempool works as
  today. The cache is an optimisation: uniqueness is guaranteed when a pair
  is installed, under the write lock, by a check that no pair with its
  `TxID` is held; a duplicate found there is dropped. So is a pair whose
  `TxID` is by then in the cache of committed `TxID`s: a block committed while
  `CheckTx` ran does not bring its transaction back. The checks that depend
  on the parameters in force (witnesses allowed, well formed, fits) are
  repeated at that point, and a pair refused there leaves no trace in the
  cache. Beyond that: the `TxID` enters the cache before `CheckTx`, so a copy that
  arrives while the first is checked is dropped, as long as the cache is on and
  keeps the entry; the mempool holds at most
  one pair for a `TxID`; and `keep-invalid-txs-in-cache` applies to pairs,
  so a pair refused by `CheckTx` can stay in the cache and its later copies
  are dropped without being checked again. Nothing valid is blocked by this:
  every other pair with that `TxID` is malformed.
- A pair refused before `CheckTx` because witnesses are forbidden, or
  because it does not fit, leaves no trace in the cache either.
- The argument above holds for cache entries made under these rules. When
  the rules come into force, and whenever `Block.MaxWitnessBytes` changes
  between zero and a positive value, the mempool clears its cache of
  `TxID`s (not the cache of committed `TxID`s) and removes every held pair
  that is not well formed under the new parameters, in the update after the
  commit. A refusal by a `CheckTx` that started before the clear changes
  nothing in the cache. More generally, a `CheckTx` that started before the
  clear and does not end with an accepted result (a refusal, a cancellation or
  a transport error) removes or changes no cache entry made after the clear,
  such as the entry of a copy that arrived after it. An entry made while
  `ENVELOPE_MARKER` had no meaning then cannot block the matching pair. Held pairs keep their uniqueness
  through the check at install.
- When a block is committed, its transactions are removed from the mempool by
  `TxID`, whatever witness the block carried. Every transaction of the block,
  whatever its result code, enters a bounded cache of committed `TxID`s, each
  with its commit height; `committed-cache-size` sets its size, and 0 turns it
  off. A transaction whose
  `TxID` is in that cache SHOULD be refused.
- Transactions are gossiped with their witnesses
  ([Mempool channel](#mempool-channel)).

## Storage and pruning

- A node stores the sidecar separately from the block, as the bytes that were
  committed.
- For every stored block that has a sidecar, the node records its **witness
  status**: `validated`, when this node processed the block with its
  witnesses, or `omitted`.
- **Sidecar pruning** is a node setting, off by default: by default a node
  keeps the sidecars it holds for as long as their blocks. An operator who
  turns it on lets the node delete sidecars, except the sidecar of a block that is saved and not yet
  applied and the sidecars in its effective window (below). Block pruning is
  unchanged: the application's `retain_height` drives it, as today, within
  the bound the retention window sets below. Deleting a sidecar does
  not change its block, the block's hash or parts, the witness status, or
  anything a block proves.
- The witness base and the validated base count only heights whose full
  block the node stores. A height for which the node holds only a signed
  header counts as a block whose
  sidecar the node does not hold and whose witnesses it has not validated.
  A store that holds no full block reports neither base.
- The **witness base** of a node is one above the highest stored block that
  has a sidecar the node does not hold, or the lowest full block it stores
  if there is none. From its witness base up to its latest block, the node holds the
  sidecar of every block that has one. Deleting a block deletes its sidecar,
  so the witness base is never below the block store's base. It is at most
  the latest height plus one.
- The **validated base** of a node is one above the highest stored block
  that has a `Block.WitnessPartSetHeader` and whose witness status is not
  `validated`, because it is `omitted` or missing, or the lowest full block
  it stores if there is none. Blocks without a sidecar do not affect it.
- The **retention window** of a node whose latest stored block is at height
  `H` is the contiguous range of heights from `L` to `H`, where `L` is the
  lowest height `h <= H` for which `H - h` is less than the largest
  `Block.WitnessRetention` in force at any height from `h` to `H + 1`; the
  window is empty when no height qualifies. With a constant value these are
  the heights above `H - Block.WitnessRetention`. A decrease, to zero
  included, releases no block early: a block stays in the window as long as
  any value in force since the block would keep it, and every height above
  it stays too, so the window has no gap and a node deletes sidecars only
  below `L`. A node MUST NOT delete a sidecar
  it holds for a block in its retention window. Peers a few heights behind
  can then complete proposals and commits, and catch up through block sync.
  `Block.WitnessRetention` is thus a minimum that every node keeps.
  The rule does not oblige a node to obtain sidecars it does not hold, such
  as those at or below its trust anchor, or those it
  deleted before the window grew. While the window is not empty, block
  pruning does not delete a block in the retention window either:
  blocks are pruned below the lower of the retain height and the lowest
  height of the window. Deleting a block deletes its sidecar.
- The node setting `sidecar-retention`, a non-negative number of blocks, 0
  by default, lets a node with sidecar pruning on keep more than the
  minimum. It is node-local: not a consensus parameter, not hashed, and not
  reported to peers except through the witness base. Its local range runs
  from `max(initial height, H - sidecar-retention + 1)` to `H`, and is empty
  when the setting is 0. The **effective window** is the contiguous range
  from the lower of `L` and the start of the local range to `H`: the
  retention window when the setting is 0, and the local range when the
  retention window is empty. Sidecar pruning deletes only sidecars below
  it. The setting does not change block
  pruning, which stays bounded by the retention window alone: an
  application that prunes blocks deletes their sidecars, whatever the
  setting. Lowering the setting lets the node delete the sidecars it no
  longer covers; its witness base then rises to what it holds.
- With constant limits the window takes at most `Block.WitnessRetention`
  times `Block.MaxWitnessBytes` of sidecar bytes; after a limit decreases,
  the bound is the sum of the limits in force at each height of the window.
  This bounds the sidecar storage of a node with sidecar pruning on whose
  `sidecar-retention` is not above `Block.WitnessRetention`; a larger
  setting raises the bound to that many blocks, and a node with pruning off
  grows with the chain.
- An **archive node** is an ordinary node with sidecar pruning off whose
  application prunes no block, and which synced from the initial height
  without a trust anchor: its witness base is the
  chain's initial height. The term is descriptive; no setting or flag
  declares it. Peers recognise one by its witness base.
- The network relies on archive nodes for history: a node that syncs blocks
  older than its peers' retention windows, in block sync without an anchor,
  obtains their sidecars
  from archive nodes and validates every witness. A network that activates
  these rules MUST run archive nodes. How many, and how much inbound
  capacity they offer, connection slots and bandwidth for the nodes that sync
  from them, is an operational requirement: Tenderdash cannot enforce that
  any exist.
- The node setting `witness-archive-peers` lists archive nodes a node uses
  for history, as addresses in the format of `persistent-peers`. Empty by
  default. The listed peers are persistent peers: they count toward the
  connection limits, but each holds a reserved slot, so ordinary peers
  cannot crowd them out. The active validator quorum's reservations are
  limited to half of `max-connections` minus the persistent peers outside the
  quorum, so a validator that lists archive peers sets `max-connections` to at
  least twice the sum of the quorum members and the persistent peers outside
  the quorum. A listed peer whose witness
  base is not the chain's initial height is reported to the operator; it stays
  a persistent peer and is not preferred for history. The setting is optional:
  no node refuses to start without it.

## Synchronization

### Block sync

By default a node that syncs validates witnesses. For every block that has a
sidecar it [requests the sidecar](#block-sync-channel) and processes the block
with its witnesses. It asks peers whose witness base is at or below the
block's height, so archive nodes for old blocks. If no connected peer holds the
sidecar, the node reports the error `sidecar unavailable: no archive peer`,
naming the setting `witness-archive-peers`, to the operator at that height,
and rotates its peers: while the sidecar of the lowest height it lacks is
unavailable, it replaces connected peers that are neither persistent nor in
a slot reserved for the active validator quorum, and that cannot serve it (the
witness base is above that height, not reported or ignored, the latest block is
below it, or the peer answered `NoWitnessResponse`), with other peers from its
address book. A replaced peer may come back only after a delay that doubles
each time it is replaced, up to 30 minutes. The node asks each new peer, repeating the error while
none holds the sidecar. Without a trust anchor, sync is best effort in this sense: the node
keeps looking until a peer that holds the witnesses appears. It MUST NOT
omit witnesses because peers lack them: peers are not trusted to decide what
a node validates.

A trust anchor is an optional operator shortcut, and releases ship none. A
node syncs without one, from archive nodes.

The **witness trust anchor** is a height and the header hash of the block at
that height, both supplied by the operator. No anchor is configured by
default, and the node refuses to start with one below the chain's initial
height. With one, block sync still verifies every block forward, as the steps
below describe: the commit for the complete `BlockID`, and the complete
`LastBlockID` against the node's state.

An attacker who holds the threshold keys of a validator quorum, current or
historic, is out of scope: such an attacker breaks the system as a whole. A
linked chain of blocks with verified commits is therefore the honest chain,
and omission rests on the commits and on the operator's anchor.

- From its next height up to and including the anchor's height, the node
  processes every block that has a `Block.WitnessPartSetHeader` with
  `witnesses_omitted`, and does not request the sidecar.
- At the anchor's height, after the commit check and before the block is
  processed, the node compares the block's header hash with the anchor's,
  whether or not the block has a sidecar. The blocks below are already applied
  by then. A match covers them too, through the complete `LastBlockID` of each
  header.
- If the hashes differ, the node panics. The error names the configured and
  the committed hash and tells the operator to check the configured height and
  hash against a trusted source first and correct them if they are wrong, then
  to wipe the node and resync. The block is neither saved nor applied, so after every restart with the same
  anchor the node reaches the same comparison and panics again.
- Block sync does not hand over to consensus until the anchor's block has
  matched and is applied. This comes before every reason to hand over, near the
  tip and after a stall included. While the anchor is above the highest height
  its peers report, the node keeps syncing and omitting, and repeatedly reports
  both heights to the operator.
- Above the anchor's height the node never omits witnesses.
- A node whose last applied height is at or above the anchor's height has
  nothing left to omit, and the anchor does not hold the handover. When block
  sync starts, it compares the anchor with the header hash it holds for that
  height. If they differ, the node panics, again after every restart with the
  same anchor. The error names both hashes and tells the operator to check the
  configured height and hash against a trusted source, and to correct or remove
  the anchor if it is wrong; if it is right, the node holds another chain. A
  mistyped anchor therefore stops a healthy node. If the node holds no header
  for that height, it ignores the anchor.

As for every block, the results of execution are compared with the header. A
block whose app hash depends on its witnesses, contrary to
[application requirement 1](#application-requirements), gives another one
without them, and the node stops at that block.

The steps for one block:

1. The block and its commit are verified as today: the part-set header is
   rebuilt from the served block bytes, and the commit for this height is
   verified against the validator set of this height for the resulting
   `BlockID`. In addition, the length of the served block bytes is checked
   against `Block.MaxBytes` of this height, and at the anchor's height the
   header hash is compared with the anchor's. This comes before
   `ProcessProposal` in every branch of step 2.
2. Exactly one of the following applies, by the block and its height:
   - **No `Block.WitnessPartSetHeader`.** No sidecar is requested. The block
     is processed as today: `witnesses` is empty and `witnesses_omitted` is
     false.
   - **A `Block.WitnessPartSetHeader`, at or below the anchor's height.** No
     sidecar is requested, and the block is processed with
     `witnesses_omitted`.
   - **A `Block.WitnessPartSetHeader`, in every other case.** The node
     requests the sidecar and processes the block with its witnesses, as
     described in step 3.
3. With a requested sidecar: if the served sidecar is longer than
   `Block.MaxWitnessBytes` of this height, the node refuses it before cutting
   it into parts. The peer is then faulty, as for any malformed response, and
   the node asks another. Otherwise the node cuts the served sidecar bytes
   into parts and compares the resulting part-set header with
   `Block.WitnessPartSetHeader`. If they differ, the peer is faulty, as a peer
   that serves a wrong block is, and the node asks another. An honest peer
   serves the bytes it validated, whose canonical cut matches. If no peer
   serves matching bytes, the node keeps trying and reports it to the
   operator. If they match, the node validates the sidecar
   ([Block validity](#block-validity)) and processes the block with its
   witnesses. An invalid sidecar or a rejection by the application stops the
   node, as in [Applying a commit](#applying-a-commit); it never falls back to
   omitting.
4. The application's verdict on the commit's vote extensions follows
   processing, as today.

Sidecars count against block sync's limits for data in flight, with one
exception: the witness request for the lowest height not yet applied is always
allowed, so that later blocks waiting to be applied cannot hold back the block
that would let them drain. A witness response is accepted only from the peer
it was requested from, for a request still outstanding; any other is refused.

A height whose sidecar no peer serves does not end block sync while the last
applied block is old. The node
stays in block sync, reports `sidecar unavailable: no archive peer` to the
operator and rotates its peers, as [Block sync](#block-sync) requires. Near the
tip, when the last applied block is recent by its time, the node may hand over
to consensus without that sidecar, unless a trust anchor holds the handover;
consensus then downloads the witness parts
([Applying a commit](#applying-a-commit)).

When block sync hands over to consensus, consensus validates every block with
its witnesses, whatever the anchor.

### ABCI handshake

When stored blocks are replayed into the application at start-up
([ABCI handshake](../consensus/consensus-recovery.md#start-up-abci-handshake)),
each block that has a sidecar and that the node has already applied is
processed with the sidecar if the node holds it, and otherwise with
`witnesses_omitted`, provided the store records a witness status for it.
Replay relies on the node's own store, as it does today: these are blocks the
node already applied, and their witness status says how. A block with a
sidecar and no recorded witness status is treated as not yet validated: it is
processed with the sidecar, which the node holds or obtains, or the node stops.

An operator who starts a node from a store produced elsewhere trusts that
store as a whole, as with a trust anchor at its latest height.

When the application is behind the node's persisted state, the handshake
replays the blocks up to that state, each with the validators and the consensus
parameters of its height. For every replayed block at a height where the rules on this
page apply:

- the sidecar is validated with the consensus parameters in force at that
  height, read from the state store; if they are no longer stored, the node
  stops;
- before `FinalizeBlock`, the result of `ProcessProposal` is compared with the
  stored header, as consensus compares it with a block it validates: the app
  hash, the results hash, `NextValidatorsHash` and `NextConsensusHash`, with the
  state of that height. A mismatch stops the node.

A block that was saved and not yet applied is processed as its witness status
says. With the status `omitted` it is processed with `witnesses_omitted`, even
if the node holds a sidecar for it. With the status `validated` it is processed
with its sidecar, which was saved together with it
([Write-ahead log and storage](#write-ahead-log-and-storage)) and is not
eligible for deletion ([Storage and pruning](#storage-and-pruning)). If that
sidecar is missing anyway, the node
obtains the sidecar or stops, as for a block without a recorded witness
status.

### State sync

State sync is not supported with these rules, and this page does not specify
it.

## P2P messages

### Consensus channel

A new message on the `DataChannel`, next to
[BlockPart](../p2p/messages/consensus.md#blockpart). Its tag is 34 in the P2P
`Envelope` and 15 in the consensus `Message` that the write-ahead log uses.

**WitnessPart**

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| height | int64 | Height of the corresponding block. | 1 |
| round | int32 | Round of the corresponding proposal. | 2 |
| part | [Part](./data_structures.md#part) | A part of the sidecar. | 3 |

As for block parts, the round of a witness part is not checked.

Two fields are added to [NewValidBlock](../p2p/messages/consensus.md#newvalidblock):

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witness_part_set_header | [PartSetHeader](./data_structures.md#partsetheader) | Witness part-set header of the announced block. Absent when the block has no sidecar or the node does not know it yet. | 6 |
| witness_parts | BitArray | Witness parts the node holds for that header. Its length must equal `witness_part_set_header.Total`. Absent, and not encoded, when `witness_part_set_header` is absent. | 7 |

The two fields extend the announcement that carries them. `is_commit` keeps
its meaning for that announcement: `false` for a polka target and `true` for
a commit target.

### Block sync channel

New messages, with the P2P `Envelope` tags 35, 36 and 37:

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `WitnessRequest` | height | int64 | Height of the block whose sidecar is requested. | 1 |
| `WitnessResponse` | height | int64 | Height of the block. | 1 |
| `WitnessResponse` | witness | bytes | The sidecar of the block, as committed. Never empty. | 2 |
| `NoWitnessResponse` | height | int64 | The peer does not hold a sidecar for this height. | 1 |

A `WitnessResponse` is at most `MaxBlockSizeBytes` long, like a
`BlockResponse`. A sidecar longer than `Block.MaxWitnessBytes` of its height
is refused before it is cut into parts ([Block sync](#block-sync), step 3). The requester knows from the block whether a sidecar exists,
so it never asks for one that does not.

One field is added to `StatusResponse`:

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witness_base | int64 | [Witness base](#storage-and-pruning) of the peer. `0` when the peer does not report one. | 3 |

The witness base is a hint for choosing whom to ask, not a promise: a peer may
prune sidecars below its effective window between its status and a request. A `NoWitnessResponse` is not
misbehaviour; the requester asks another peer. A witness base below the
peer's `base` or above its `height` plus one is ignored. What remains
misbehaviour is serving a sidecar that does not match the block's commitment
([Block sync](#block-sync), step 3).

### P2P handshake

Unchanged, and `P2PProtocol` keeps its value. No flag is added to
`NodeInfo`: a node chooses whom to ask for old sidecars by the witness base
its peers report in `StatusResponse` ([Block sync channel](#block-sync-channel)),
which tells an archive node from the others.

### Sending before activation

A node MUST NOT send a message with the `Envelope` tags 34 to 37
(`WitnessPart`, `WitnessRequest`, `WitnessResponse`, `NoWitnessResponse`)
before activation. An earlier release drops such a message as unrecognised
and lowers the sender's peer score. These messages concern only blocks with
a sidecar, and no block before activation has one; a test checks that a node
sends none of them before activation. An earlier release skips the new fields
of existing messages.

### Mempool channel

One field is added to [Txs](../p2p/messages/mempool.md#txs):

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witnesses | repeated bytes | Witnesses of `txs`. Either empty or one entry per transaction. | 2 |

## RPC

Changes to the [RPC](../rpc/README.md). A transaction hash is the `TxID`
everywhere, as today. Events and the transaction index are unchanged and do not
contain witnesses.

| Route | Change |
| --- | --- |
| `broadcast_tx` and its deprecated variants, `check_tx` | New optional parameter `witness`. Except in `broadcast_tx_async`, refusals before `CheckTx` have their own codes: `TxMalformed` (-32007) for a [malformed](#witness-envelope) pair, `WitnessesForbidden` (-32008) for a pair with a witness while witnesses are forbidden, and the existing `TxTooLarge` (-32001) for a pair that does not fit. |
| `unconfirmed_txs`, `unconfirmed_tx` | The result includes the witness of each transaction. |
| `tx` | The result includes the witness the transaction was committed with, read from the stored sidecar by height and index. The result distinguishes an empty witness from a sidecar the node does not hold. |
| `tx_search` | Unchanged: it returns no witnesses, so a page of results is not enlarged by witness bytes. A client reads the witness of a result with `tx`. |
| `block`, `block_by_hash` | They return the block, which carries `witness_part_set_header` from `CONSENSUS_VERSION_3`, without witnesses. |
| `block_witness` (new) | Returns the sidecar of a height, or an error when the node does not hold it. |
| `status` | The sync information reports the [witness base and the validated base](#storage-and-pruning). Both are absent when the node stores no full block. |

A witness returned over RPC is not authenticated by Tenderdash: the proof
returned by `tx` with `prove = true` covers the transaction, whose envelope
commits to its witness, and a client checks a returned witness by hashing it
and comparing the result with the witness hash of the envelope. See
[Light clients](#light-clients).

### Duplicate transactions

`broadcast_tx`, `broadcast_tx_sync` and `broadcast_tx_commit` answer a
transaction they do not check again as follows. The cache of committed
`TxID`s, and the transaction index when it is enabled, are consulted before
the mempool's cache, so a committed transaction is answered as committed:

- the existing `TxAlreadyExists` error (code -32000) when the `TxID` is in
  the cache and no refusal is stored for it: a pair with that `TxID` is
  held, is being checked, or was dropped after `CheckTx`;
- the stored `CheckTx` response that refused it, when the pair was refused
  and its `TxID` is kept in the cache by `keep-invalid-txs-in-cache`, as
  Tenderdash answers a refused transaction today
  ([#1530](https://github.com/dashpay/tenderdash/pull/1530));
  `broadcast_tx_commit` reports it, like any refusal by `CheckTx`, as an error
  that names only its code. A response too
  large to store is answered with `TxAlreadyExists`;
- a new error, `TxAlreadyCommitted` (code -32006), when the `TxID` is in the
  [cache of committed `TxID`s](#mempool). Its `data` is a JSON string
  holding the commit height in decimal, for example `"12345"`. A node with the transaction index enabled SHOULD also consult the
  index, which keeps the answer available after the cache entry is evicted.
  Without either, no such answer is given.

A malformed pair gets none of these answers: it is refused with `TxMalformed`.
A well-formed pair whose `TxID` is known as committed is answered with
`TxAlreadyCommitted` even when the parameters now in force would refuse it.
A pair that `CheckTx` accepted and
that the check at install then drops as a duplicate is answered with
`TxAlreadyExists`, or with `TxAlreadyCommitted` when its `TxID` has been
committed; a pair that check refuses for a
parameter reason is answered with the code of the matching refusal before
`CheckTx` (`TxMalformed`, `WitnessesForbidden` or `TxTooLarge`).

None of these answers is proof. A transaction held in the mempool may still be
dropped or refused, and a client learns that a transaction with that `TxID` was
committed only from a proof of its inclusion in an authenticated block. The absence of these answers says
nothing about the transaction. Only RPC callers receive these answers; a
peer that relays a duplicate learns only that it is one. `broadcast_tx_async`
returns before the pair is checked and reports neither duplicates nor refusals.

## Light clients

Carrying witnesses does not affect light clients. Headers are laid out and
hashed as today, commits and `DataHash` proofs are verified as today, and no
sidecar is needed. The other change of `CONSENSUS_VERSION_3`, the full
parameter commitment ([#1593](https://github.com/dashpay/tenderdash/pull/1593)), has its own
requirements for light clients.

A sidecar can be authenticated only with the bytes of its block, through
`Block.WitnessPartSetHeader`, or, before the block is assembled, by the
proposer's signature on the proposal. The header does not commit to witnesses
directly. An envelope commits to its witness, so a `DataHash` proof of the
transaction together with the witness bytes shows that the transaction was
committed with that witness. Checking the commitment needs only SHA-256 and
the [envelope](#witness-envelope) layout.

## Security considerations

1. **Validation before voting.** Safety rests on validators validating
   witnesses before they sign. The rule in
   [Processing a block](#processing-a-block) covers every path to a signature.
2. **Consensus never omits.** A node that follows consensus validates every
   witness, also when a commit arrives before the sidecar. An attacker who
   withholds the sidecar can delay such a node; it cannot make it execute a
   transaction without checking its authorization.
3. **Omission is an operator's decision.** Witnesses are omitted only in block
   sync, up to the height of a trust anchor the operator configured, and on
   handshake replay of blocks from the node's own store, by their stored
   witness status ([ABCI handshake](#abci-handshake)): blocks the node
   applied before, and a block it saved with the status `omitted` and has not
   applied yet. Peers cannot cause omission: the configured height alone
   decides it. For these blocks the node relies on the commits, which it
   verifies block by block, and on the anchor, which it compares at the
   anchor's height, after the blocks below are applied; until then it relies on
   the commits alone. An attacker who holds
   a quorum's threshold keys, current or historic, is out of scope
   ([Block sync](#block-sync)).
4. **An invalid committed block is reported, not applied.** A node that finds
   a committed block invalid because of its witnesses reports it and stops;
   it never omits the witnesses instead. Keeping the offending bytes is a
   recommendation, not a guarantee. See
   [Applying a commit](#applying-a-commit).
5. **This page does not make consensus post-quantum.** No signature scheme of
   consensus or of the P2P layer changes; the sign bytes of a proposal gain
   one field. Light clients rely on commits. Witnesses are
   omitted on two paths (item 3). In block sync, the node relies on the
   commits and on the operator's anchor, a header hash linked to its ancestors
   through `LastBlockID`. On handshake replay, it relies on the
   witness status it stored for its own blocks. After sidecars are
   pruned, a transaction still commits to its witness, and its authorization
   can be re-validated by anyone who kept the witness bytes.
6. **Mempool poisoning.** A pair whose witness does not match its
   transaction costs a node one hash: Tenderdash drops it before `CheckTx`
   and keeps no trace of it, so it cannot block the matching pair
   ([Mempool](#mempool)). Every pair that passes that check is the only pair
   its `TxID` can name, so the cache that drops copies of a pair in flight
   while it keeps the entry,
   and `keep-invalid-txs-in-cache`, which remembers refused `TxID`s, work
   as they do today and block nothing valid.
7. **Witness malleability.** Tenderdash cannot tell a canonical witness from a
   padded one. See application requirement 4.
8. **Divergent execution.** An application that breaks requirement 1 or 2
   makes nodes that omit witnesses stop, or diverge silently in results that
   are not hashed.
9. **Availability.** The network relies on archive nodes for sidecars older
   than the retention window, for history and for new nodes that sync
   blocks. Sidecar pruning is off by default, so every node that synced
   from the initial height without a trust anchor is one unless its
   operator turned pruning on or its application prunes blocks.
   How many exist is still an operational requirement of the network;
   Tenderdash cannot enforce it. Without any, a node that syncs such blocks
   reports an explicit error and keeps looking for a peer that holds them,
   unless its operator configures a trust anchor.
10. **Resource bounds.** Witness parts are accepted only into a part set whose
    header the proposer signed or the block commits to, and which is within
    the bounds of its height. The sidecar is bounded by
    `Block.MaxWitnessBytes`, and a block with its sidecar by
    `MaxBlockSizeBytes` minus 1 MiB.

## Out of scope

- The format, the versioning and the signature schemes of witnesses, and the
  body of an envelope. They belong to the application.
- Fees and discounts for witness bytes, and a budget of witness verifications
  per block.
- Proofs that a sidecar is available, such as erasure coding or sampling.
- A commitment to witnesses in the header. Envelopes commit to their
  witnesses, which gives compact witness proofs through `DataHash`.
- Peer penalties and per-peer rate limits for pairs whose witness fails
  `CheckTx`.

## Test vectors

Cases for tests: a pair whose witness does not match
its envelope, dropped before `CheckTx` without a trace, followed by the
matching pair, which is checked and admitted; an envelope beside an empty
witness, an envelope of 33 bytes, an envelope of an unknown version, and a
transaction without the marker beside a non-empty witness, each malformed;
two copies of one pair that arrive while the first is in `CheckTx`, of which
the second is dropped; a `TxID` refused below version 3 and cached, followed
after activation by the matching well-formed pair, which is checked; a
resubmitted refused pair answered with its stored `CheckTx` response; two copies of one pair, the second submitted after the cache clear at activation and before the `CheckTx` of the first ends, both checked, of which one is installed and the other dropped at install and answered `TxAlreadyExists`; a genesis at consensus version 3 without the proposer liveness pair, which is refused; a retention window after a decrease, which stays contiguous; an effective window with `sidecar-retention` above and below `Block.WitnessRetention`; a block with an envelope and no
`WitnessPartSetHeader`, and one with the field and no envelope, each
invalid; a block below version 3 whose field 6 is well formed, of another
wire type, or does not decode as a `PartSetHeader`, each judged as the same
block without it, with the block ID of its committed bytes; canonical and non-canonical
sidecar encodings with empty and non-empty entries; sidecars of one part, of
exactly one full part and of several parts; proposal sign bytes with and
without `witness_part_set_header`; `HashedParamsV2` with a zero and a
positive `max_witness_bytes` and `witness_retention`; a block-group update that
changes only `max_bytes` and resends both witness parameters, and one that
leaves them out and so sets both to zero; an activation update and a version 3
genesis that leave either of them out or state it as zero, and a
`ResponseInitChain` that clears or sets either to zero in the merged initial
parameters at consensus version 3 or higher, all rejected; the retention window after a decrease
of `witness_retention`, to zero included, with the last block that carries a
sidecar; a
`RequestProcessProposal` and a `ResponsePrepareProposal` at the size limits; a
duplicate broadcast of a transaction committed with an error result, answered
`TxAlreadyCommitted` while its `TxID` is also in the mempool's cache; a witness part whose proof holds
and whose length breaks the cut; a witness part whose
Merkle proof holds with a `Proof.Total` that differs from the header's
`Total`; a trust anchor whose hash differs from the header hash of the
committed block at its height, which panics the node there and again after a
restart; a trust anchor that matches, after which block sync requests sidecars
again and may hand over to consensus; a trust anchor above the height of every
peer, which holds the handover near the tip and after a stall and is reported;
one at or below the last applied height, which does not hold it; and one below
the initial height, which is refused.
